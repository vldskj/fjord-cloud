package store

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrImageNameTaken is returned when the project, or the public images, already have an image with the same name.
	// ErrRecreated refuses to delete something when another of the same name has taken its place.
	ErrRecreated = errors.New("it was deleted and made again")
	// ErrTooManyPendingUploads refuses to register one more image to upload.
	ErrTooManyPendingUploads = errors.New("too many images of the project wait for their upload")
	ErrImageNameTaken        = errors.New("an image with this name already exists in the project")
	// ErrImageInUse is returned when deleting an image that virtual machines still reference.
	ErrImageInUse = errors.New("image is used by virtual machines")
	// ErrImageSourceURLInvalid is returned when the image URL is not an absolute http(s) URL.
	ErrImageSourceURLInvalid = errors.New("image source url must be an http or https url")
	// ErrImageOSTypeInvalid is returned for an OS type other than linux or windows.
	ErrImageOSTypeInvalid = errors.New("image os type must be linux or windows")
	// ErrImageFormatInvalid is returned for a format other than disk or iso.
	ErrImageFormatInvalid = errors.New("image format must be disk or iso")
	// ErrImageIsISO is returned when a VM's disk would be made from an install ISO.
	ErrImageIsISO = errors.New("an install iso cannot be a virtual machine's disk")
	// ErrImageNotISO is returned when an install or driver ISO is a disk image.
	ErrImageNotISO = errors.New("the image is not an iso")
	// ErrImageFirmwareInvalid is returned for a firmware other than bios or efi.
	ErrImageFirmwareInvalid = errors.New("image firmware must be bios or efi")
)

// ValidateImageInput checks the fields of an image registration and returns it trimmed.
func ValidateImageInput(input domain.CreateImageInput) (domain.CreateImageInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.OSType = strings.TrimSpace(input.OSType)
	input.SourceURL = strings.TrimSpace(input.SourceURL)
	parsed, err := url.Parse(input.SourceURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return input, ErrImageSourceURLInvalid
	}
	if input.OSType != "linux" && input.OSType != "windows" {
		return input, ErrImageOSTypeInvalid
	}
	if input.Format == "" {
		input.Format = domain.ImageFormatDisk
	}
	if input.Firmware == "" {
		input.Firmware = domain.FirmwareBIOS
	}
	if input.Format != domain.ImageFormatDisk && input.Format != domain.ImageFormatISO {
		return input, ErrImageFormatInvalid
	}
	if input.Firmware != domain.FirmwareBIOS && input.Firmware != domain.FirmwareEFI {
		return input, ErrImageFirmwareInvalid
	}
	return input, nil
}

// CreateImage registers a project image as Ready. There is no separate import step: CDI pulls the URL into
// each VM's root disk when the VM is created.
func (p *Postgres) CreateImage(ctx context.Context, projectID string, input domain.CreateImageInput) (domain.Image, error) {
	return p.createImage(ctx, &projectID, input)
}

// CreatePublicImage registers an image every project can use. Its ID is public-<name>.
func (p *Postgres) CreatePublicImage(ctx context.Context, input domain.CreateImageInput) (domain.Image, error) {
	return p.createImage(ctx, nil, input)
}

// createImage inserts a project image (projectID set) or a public image (projectID nil). Names are unique
// within a project and among public images; a project image may share a public image's name.
func (p *Postgres) createImage(ctx context.Context, projectID *string, input domain.CreateImageInput) (domain.Image, error) {
	input, err := ValidateImageInput(input)
	if err != nil {
		return domain.Image{}, err
	}
	if input.Name == "" {
		return domain.Image{}, errors.New("image name is required")
	}
	scope, idPrefix := "public", "public"
	if projectID != nil {
		scope, idPrefix = "project", *projectID
	}
	id := makeVirtualMachineID(idPrefix, input.Name)
	// An image of known size is imported into the cluster first and is Importing until its cache is Ready.
	// One of unknown size (not qcow2) cannot be sized for a cache; it is Ready at once and VMs download it.
	status, cacheVolume, cacheStatus := "Ready", "", ""
	if input.Cache && input.VirtualSizeBytes != nil {
		status, cacheVolume, cacheStatus = "Importing", domain.ImageCacheVolumeName(id), domain.ImageCachePending
	}
	image, err := insertImage(ctx, p, projectID, `
INSERT INTO images (id, project_id, name, os_type, source_url, status, virtual_size_bytes, scope, cache_volume, cache_status, format, firmware)
SELECT $1, $2, $3, $4, $5, $8, $6, $7, NULLIF($9, ''), $10, $11, $12
WHERE NOT EXISTS (
  SELECT 1 FROM images
  WHERE scope = $7 AND project_id IS NOT DISTINCT FROM $2 AND lower(name) = lower($3)
)
ON CONFLICT (id) DO NOTHING
RETURNING `+imageSelectColumns, id, projectID, input.Name, input.OSType, input.SourceURL, input.VirtualSizeBytes, scope, status, cacheVolume, cacheStatus, input.Format, input.Firmware)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Image{}, ErrImageNameTaken
	}
	setMinRootDisk(&image)
	return image, err
}

// maxPendingUploads is how many images of a project may be registered and not uploaded yet. Each has a volume from the
// start, whether or not its file ever comes.
const maxPendingUploads = 10

// insertImage runs an insert that returns the image, within the quota of its project. A public image has none.
func insertImage(ctx context.Context, p *Postgres, projectID *string, sql string, args ...any) (domain.Image, error) {
	insert := func(q queryer) (domain.Image, error) {
		var image domain.Image
		err := q.QueryRow(ctx, sql, args...).Scan(imageColumns(&image)...)
		return image, err
	}
	if projectID == nil {
		return insert(p.pool)
	}
	return inQuota(ctx, p, *projectID, func(tx pgx.Tx) (domain.Image, error) {
		image, err := insert(tx)
		if err != nil || image.Status != "Uploading" {
			return image, err
		}
		var pending int
		err = tx.QueryRow(ctx, `SELECT count(*) FROM images WHERE project_id = $1 AND status = 'Uploading'`, *projectID).Scan(&pending)
		if err == nil && pending > maxPendingUploads {
			err = ErrTooManyPendingUploads
		}
		return image, err
	})
}

// imageVMBackups counts the VM backups that make VMs from the image of the row: those being made or ready.
const imageVMBackups = `(SELECT count(*) FROM backups b WHERE b.kind = 'vm' AND b.vm_settings->>'imageId' = images.id
    AND b.status IN ('` + domain.BackupQueued + `', '` + domain.BackupRunning + `', '` + domain.BackupReady + `'))`

// ListPublicImages returns the public images with how many VMs use each and how many VM backups need each, across all
// projects.
func (p *Postgres) ListPublicImages(ctx context.Context) ([]domain.Image, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+imageSelectColumns+`, (SELECT count(*) FROM virtual_machines v WHERE v.image_id = images.id OR v.driver_iso_image_id = images.id OR v.media_image_id = images.id),
  `+imageVMBackups+`
FROM images
WHERE scope = 'public'
ORDER BY created_at DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var images []domain.Image
	for rows.Next() {
		var image domain.Image
		var vmCount, vmBackups int
		if err := scanImage(withColumns{rows, []any{&vmCount, &vmBackups}}, &image); err != nil {
			return nil, err
		}
		image.VMBackups = &vmBackups
		image.VMCount = &vmCount
		images = append(images, image)
	}
	return images, rows.Err()
}

// DeletePublicImage removes a public image that no VM in any project references. See deleteImage for createdAt and
// deleteCache.
func (p *Postgres) DeletePublicImage(ctx context.Context, imageID string, createdAt time.Time, deleteCache func()) error {
	return p.deleteImage(ctx, "scope = 'public' AND $1 = ''", "", imageID, createdAt, deleteCache)
}

// DeleteImage removes an image of a project that no virtual machine references. See deleteImage for createdAt and
// deleteCache.
func (p *Postgres) DeleteImage(ctx context.Context, projectID string, imageID string, createdAt time.Time, deleteCache func()) error {
	return p.deleteImage(ctx, "project_id = $1", projectID, imageID, createdAt, deleteCache)
}

// deleteImage deletes an image that is of its owner. An image made after another of the same name was deleted has the
// ID of that one, so createdAt says which of them is meant; zero is whichever there is.
// deleteCache, if any, runs once the image is sure to go and before its row does: the cache is named after the ID, and
// until deleteCache has returned the name stays taken and no VM is made from the image (imageForVM). A cache it could not
// delete in time is left: the image cache replaces or sweeps it.
func (p *Postgres) deleteImage(ctx context.Context, owned, owner, imageID string, createdAt time.Time, deleteCache func()) error {
	mayGo := func(q queryer, lock string) error {
		var created time.Time
		err := q.QueryRow(ctx, `SELECT created_at FROM images WHERE `+owned+` AND id = $2`+lock, owner, imageID).Scan(&created)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrImageNotFound
		}
		if err != nil {
			return err
		}
		if !createdAt.IsZero() && !createdAt.Equal(created) {
			return ErrRecreated
		}
		var inUse bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM virtual_machines WHERE image_id = $1 OR driver_iso_image_id = $1 OR media_image_id = $1)`, imageID).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return ErrImageInUse
		}
		return nil
	}
	// First without the lock, which would refuse a VM made meanwhile from an image that stays.
	if err := mayGo(p.pool, ""); err != nil {
		return err
	}
	tx, end, err := p.beginForCluster(ctx)
	if err != nil {
		return err
	}
	defer end()
	if err := mayGo(tx, " FOR UPDATE"); err != nil {
		return err
	}
	if deleteCache != nil {
		deleteCache()
	}
	ctx, cancel := afterCluster(ctx)
	defer cancel()
	if _, err := tx.Exec(ctx, `DELETE FROM images WHERE id = $1`, imageID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// imageSelectColumns is the column list imageColumns scans. A public image has no project; it reads as "".
const imageSelectColumns = "id, COALESCE(project_id, ''), name, os_type, source_url, status, created_at, virtual_size_bytes, scope, COALESCE(cache_volume, ''), cache_status, status_message, source_kind, COALESCE(source_snapshot_id, ''), source_name, format, firmware, progress, min_root_disk_bytes"

// imageColumns lists scan targets in the order of imageSelectColumns.
func imageColumns(image *domain.Image) []any {
	return []any{&image.ID, &image.ProjectID, &image.Name, &image.OSType, &image.SourceURL, &image.Status, &image.CreatedAt, &image.VirtualSizeBytes, &image.Scope, &image.CacheVolume, &image.CacheStatus, &image.StatusMessage,
		&image.SourceKind, &image.SourceSnapshotID, &image.SourceName, &image.Format, &image.Firmware, &image.Progress, &image.MinRootDiskBytes}
}

// withColumns reads the columns a query selects after an image's own into more.
type withColumns struct {
	pgx.Row
	more []any
}

func (r withColumns) Scan(dest ...any) error { return r.Row.Scan(append(dest, r.more...)...) }

func scanImage(row pgx.Row, image *domain.Image) error {
	if err := row.Scan(imageColumns(image)...); err != nil {
		return err
	}
	setMinRootDisk(image)
	image.StatusReason = ImageReason(image.StatusMessage)
	image.NoCloudInit = image.IgnoresCloudInit()
	return nil
}

func setMinRootDisk(image *domain.Image) {
	if image.MinRootDiskBytes != nil {
		return // stored for images made from a root disk
	}
	if image.VirtualSizeBytes != nil {
		min := domain.MinRootDiskBytes(*image.VirtualSizeBytes)
		image.MinRootDiskBytes = &min
	}
}

// SetImageVirtualSize records the probed virtual size of an image.
func (p *Postgres) SetImageVirtualSize(ctx context.Context, imageID string, virtualSizeBytes int64) error {
	_, err := p.pool.Exec(ctx, `UPDATE images SET virtual_size_bytes = $2 WHERE id = $1`, imageID, virtualSizeBytes)
	return err
}

// ListImagesWithoutVirtualSize returns images of every project whose size has not been probed yet.
func (p *Postgres) ListImagesWithoutVirtualSize(ctx context.Context) ([]domain.Image, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+imageSelectColumns+`
FROM images
WHERE virtual_size_bytes IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var images []domain.Image
	for rows.Next() {
		var image domain.Image
		if err := scanImage(rows, &image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	return images, rows.Err()
}

// ListImagesWithCache returns images of known size whose cache is to be built, is importing, or is Ready
// (checked for a lost volume). Failed caches are not retried.
func (p *Postgres) ListImagesWithCache(ctx context.Context) ([]domain.Image, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+imageSelectColumns+`
FROM images
WHERE virtual_size_bytes IS NOT NULL
  AND (cache_status IN ('Pending', 'Importing', 'Ready') OR (cache_status = '' AND status = 'Ready'))
ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var images []domain.Image
	for rows.Next() {
		var image domain.Image
		if err := scanImage(rows, &image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	return images, rows.Err()
}

// SetImageCacheState records the image cache reconciler's view of an image, only if the image still has the
// cache status the reconciler read (from). It reports false when the image was deleted or changed meanwhile, and when
// an image of a project had no cache so far and the project's quota has no room for one.
func (p *Postgres) SetImageCacheState(ctx context.Context, imageID string, from string, state domain.ImageCacheState) (bool, error) {
	set := func(q interface {
		Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	}) (bool, error) {
		tag, err := q.Exec(ctx, `
UPDATE images SET cache_volume = NULLIF($2, ''), cache_status = $3, status = $4, status_message = $5
WHERE id = $1 AND cache_status = $6`,
			imageID, state.CacheVolume, state.CacheStatus, state.Status, state.StatusMessage, from)
		return tag.RowsAffected() == 1, err
	}
	if from != "" {
		return set(p.pool)
	}
	var projectID *string
	err := p.pool.QueryRow(ctx, `SELECT project_id FROM images WHERE id = $1`, imageID).Scan(&projectID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case projectID == nil:
		return set(p.pool)
	}
	saved, err := inQuota(ctx, p, *projectID, func(tx pgx.Tx) (bool, error) { return set(tx) })
	if quota := (*QuotaError)(nil); errors.As(err, &quota) {
		return false, nil
	}
	return saved, err
}

// ImageCacheVolumes returns the cache volume names that existing images own. One that failed owns none: its volume was
// deleted, or is still to be.
func (p *Postgres) ImageCacheVolumes(ctx context.Context) (map[string]bool, error) {
	rows, err := p.pool.Query(ctx, `SELECT cache_volume FROM images WHERE cache_volume IS NOT NULL AND cache_status <> 'Failed'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		owned[name] = true
	}
	return owned, rows.Err()
}

// CreateSnapshotImage registers a project image filled from a root disk snapshot. Its cache is the
// snapshot's size, and so is the smallest root disk it fits: the root disk it was taken from.
func (p *Postgres) CreateSnapshotImage(ctx context.Context, projectID string, input domain.CreateSnapshotImageInput) (domain.Image, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		return domain.Image{}, errors.New("image name is required")
	}
	if input.OSType != "linux" && input.OSType != "windows" {
		return domain.Image{}, ErrImageOSTypeInvalid
	}
	if input.Firmware == "" {
		input.Firmware = domain.FirmwareBIOS
	}
	if input.Firmware != domain.FirmwareBIOS && input.Firmware != domain.FirmwareEFI {
		return domain.Image{}, ErrImageFirmwareInvalid
	}
	id := makeVirtualMachineID(projectID, input.Name)
	size := input.Snapshot.SizeBytes
	sourceName := input.Snapshot.Name
	if input.Snapshot.VMName != "" {
		sourceName += " (" + input.Snapshot.VMName + ")"
	}
	image, err := insertImage(ctx, p, &projectID, `
INSERT INTO images (id, project_id, name, os_type, source_url, status, virtual_size_bytes, min_root_disk_bytes, scope,
  cache_volume, cache_status, source_kind, source_snapshot_id, source_name, format, firmware)
SELECT $1, $2, $3, $4, '', 'Importing', $5, $5, 'project', $6, $7, $8, $9, $10, $11, $12
WHERE NOT EXISTS (
  SELECT 1 FROM images WHERE scope = 'project' AND project_id = $2 AND lower(name) = lower($3)
)
ON CONFLICT (id) DO NOTHING
RETURNING `+imageSelectColumns, id, projectID, input.Name, input.OSType, size, domain.ImageCacheVolumeName(id), domain.ImageCachePending,
		domain.ImageSourceSnapshot, input.Snapshot.ID, sourceName, domain.ImageFormatDisk, input.Firmware)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Image{}, ErrImageNameTaken
	}
	setMinRootDisk(&image)
	return image, err
}

// CreateUploadImage registers an image whose file is uploaded next: a project image, or a public one when
// projectID is nil. It is Uploading until the file has been sent, and its cache is sized for the file.
func (p *Postgres) CreateUploadImage(ctx context.Context, projectID *string, input domain.CreateUploadImageInput) (domain.Image, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		return domain.Image{}, errors.New("image name is required")
	}
	if input.OSType != "linux" && input.OSType != "windows" {
		return domain.Image{}, ErrImageOSTypeInvalid
	}
	if input.Format == "" {
		input.Format = domain.ImageFormatDisk
	}
	if input.Format != domain.ImageFormatDisk && input.Format != domain.ImageFormatISO {
		return domain.Image{}, ErrImageFormatInvalid
	}
	if input.VirtualSizeBytes <= 0 {
		return domain.Image{}, errors.New("image size is required")
	}
	scope, idPrefix := "public", "public"
	if projectID != nil {
		scope, idPrefix = "project", *projectID
	}
	id := makeVirtualMachineID(idPrefix, input.Name)
	image, err := insertImage(ctx, p, projectID, `
INSERT INTO images (id, project_id, name, os_type, source_url, status, virtual_size_bytes, scope,
  cache_volume, cache_status, source_kind, source_name, format, firmware)
SELECT $1, $2, $3, $4, '', 'Uploading', $5, $6, $7, $8, $9, $10, $11, $12
WHERE NOT EXISTS (
  SELECT 1 FROM images WHERE scope = $6 AND project_id IS NOT DISTINCT FROM $2 AND lower(name) = lower($3)
)
ON CONFLICT (id) DO NOTHING
RETURNING `+imageSelectColumns, id, projectID, input.Name, input.OSType, input.VirtualSizeBytes, scope, domain.ImageCacheVolumeName(id),
		domain.ImageCachePending, domain.ImageSourceUpload, input.FileName, input.Format, domain.FirmwareBIOS)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Image{}, ErrImageNameTaken
	}
	setMinRootDisk(&image)
	return image, err
}

// FinishImageUpload records that an upload's file has been sent: CDI now converts it, and the image is
// Importing until its cache is Ready. It reports false when the image is gone or no longer Uploading. One registered at
// another time than createdAt is another image of the same name.
func (p *Postgres) FinishImageUpload(ctx context.Context, imageID string, createdAt time.Time) (bool, error) {
	tag, err := p.pool.Exec(ctx, `UPDATE images SET status = 'Importing', progress = NULL WHERE id = $1 AND created_at = $2 AND status = 'Uploading'`,
		imageID, createdAt)
	return tag.RowsAffected() == 1, err
}

// FailImageUpload fails an image whose upload broke off. It reports false when the image is gone or no longer
// Uploading, so a finished upload is never failed late. See FinishImageUpload for createdAt.
func (p *Postgres) FailImageUpload(ctx context.Context, imageID string, createdAt time.Time, message string) (bool, error) {
	tag, err := p.pool.Exec(ctx, `
UPDATE images SET status = 'Failed', cache_status = $2, status_message = $3, progress = NULL
WHERE id = $1 AND created_at = $4 AND status = 'Uploading'`, imageID, domain.ImageCacheFailed, message, createdAt)
	return tag.RowsAffected() == 1, err
}

// ListImagesFillingFrom returns the images still being filled from a snapshot.
func (p *Postgres) ListImagesFillingFrom(ctx context.Context, projectID, snapshotID string) ([]domain.Image, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+imageSelectColumns+`
FROM images
WHERE project_id = $1 AND source_snapshot_id = $2 AND cache_status IN ('Pending', 'Importing')
ORDER BY created_at`, projectID, snapshotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	images := []domain.Image{}
	for rows.Next() {
		var image domain.Image
		if err := scanImage(rows, &image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	return images, rows.Err()
}

// SetImageProgress records how far an image has been filled; nil clears it. See FinishImageUpload for createdAt.
func (p *Postgres) SetImageProgress(ctx context.Context, imageID string, createdAt time.Time, progress *int) error {
	_, err := p.pool.Exec(ctx, `UPDATE images SET progress = $3 WHERE id = $1 AND created_at = $2`, imageID, createdAt, progress)
	return err
}

// ImageFirmwareOfVM returns the OS type and firmware a VM runs with, for an image made from it.
func (p *Postgres) ImageFirmwareOfVM(ctx context.Context, projectID, vmID string) (string, string, error) {
	var osType, firmware string
	err := p.pool.QueryRow(ctx, `
SELECT os_type, firmware
FROM virtual_machines
WHERE project_id = $1 AND id = $2`, projectID, vmID).Scan(&osType, &firmware)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return osType, firmware, err
}
