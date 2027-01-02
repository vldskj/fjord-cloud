package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrVolumeNameInvalid is returned for a name that is not a lowercase DNS label.
	ErrVolumeNameInvalid = errors.New("volume name must be lowercase letters, digits and hyphens, starting and ending with a letter or digit")
	// ErrVolumeNameTaken is returned when the project already has a volume with that name.
	ErrVolumeNameTaken = errors.New("a volume with this name already exists in the project")
	// ErrVolumeNotFound is returned when the volume does not exist in the project.
	ErrVolumeNotFound = errors.New("volume not found")
	// ErrVolumeAttached is returned when deleting a volume that is attached to a virtual machine.
	ErrVolumeAttached = errors.New("volume is attached to a virtual machine")
	// ErrVolumeSizeOutOfRange is returned for a size outside 1–1024 GiB.
	ErrVolumeSizeOutOfRange = errors.New("volume size must be between 1 and 1024 GiB")
	// ErrVolumeLimitReached is returned when the virtual machine already has the most volumes it can take.
	ErrVolumeLimitReached = errors.New("the virtual machine already has 8 volumes attached")
	// ErrVolumeOtherVM is returned when attaching a volume that is attached to another virtual machine.
	ErrVolumeOtherVM = errors.New("volume is attached to another virtual machine")
	// ErrVolumeReverting is returned when a volume is being reverted to a snapshot.
	ErrVolumeReverting = errors.New("volume is being reverted to a snapshot")
	// ErrRevertChanged is returned when finishing or ending a revert that is no longer the one under way.
	ErrRevertChanged = errors.New("the volume is not being reverted to that snapshot")
)

var volumeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

const volumeSelectColumns = `id, project_id, name, size_bytes, COALESCE(vm_id, ''), COALESCE(source_snapshot_id, ''), disk_generation, revert_disk, COALESCE(reverting_to, ''), COALESCE(revert_error, ''), COALESCE(source_backup_id, ''), restore_state, restore_error, created_at`

func scanVolume(row pgx.Row) (domain.Volume, error) {
	var v domain.Volume
	err := row.Scan(&v.ID, &v.ProjectID, &v.Name, &v.SizeBytes, &v.VMID, &v.SourceSnapshotID, &v.DiskGeneration, &v.RevertDisk, &v.RevertingTo, &v.RevertError, &v.SourceBackupID, &v.RestoreState, &v.RestoreError, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Volume{}, ErrVolumeNotFound
	}
	v.RestoreReason = RestoreReason(v.RestoreError)
	v.RevertReason = RevertReason(v.RevertError)
	return v, err
}

// ValidateVolumeInput checks a volume's name and size before anything is created.
func ValidateVolumeInput(in domain.CreateVolumeInput) error {
	if !volumeName.MatchString(strings.TrimSpace(in.Name)) {
		return ErrVolumeNameInvalid
	}
	if in.SizeGiB < domain.VolumeMinGiB || in.SizeGiB > domain.VolumeMaxGiB {
		return ErrVolumeSizeOutOfRange
	}
	return nil
}

func (p *Postgres) CreateVolume(ctx context.Context, projectID string, in domain.CreateVolumeInput) (domain.Volume, error) {
	if err := ValidateVolumeInput(in); err != nil {
		return domain.Volume{}, err
	}
	name := strings.TrimSpace(in.Name)
	v, err := inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Volume, error) {
		return scanVolume(tx.QueryRow(ctx, `
INSERT INTO volumes (id, project_id, name, size_bytes)
VALUES ($1, $2, $3, $4)
RETURNING `+volumeSelectColumns, newVolumeID(projectID, name), projectID, name, int64(in.SizeGiB)<<30))
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Volume{}, ErrVolumeNameTaken
	}
	return v, err
}

// newVolumeID gives every created volume its own ID. A name deleted and created again must not reuse the
// old ID: the cluster may still be removing the old DataVolume of that name.
func newVolumeID(projectID string, name string) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return makeVirtualMachineID(projectID, name) + "-" + hex.EncodeToString(b)
}

func (p *Postgres) ListVolumes(ctx context.Context, projectID string) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `WHERE project_id = $1 ORDER BY created_at, id`, projectID)
}

// ListVolumesOfVM returns the volumes attached to a virtual machine, oldest first.
func (p *Postgres) ListVolumesOfVM(ctx context.Context, projectID string, vmID string) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `WHERE project_id = $1 AND vm_id = $2 ORDER BY created_at, id`, projectID, vmID)
}

func (p *Postgres) listVolumes(ctx context.Context, where string, args ...any) ([]domain.Volume, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+volumeSelectColumns+` FROM volumes `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	volumes := []domain.Volume{}
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, v)
	}
	return volumes, rows.Err()
}

func (p *Postgres) GetVolume(ctx context.Context, projectID string, id string) (domain.Volume, error) {
	return scanVolume(p.pool.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2`, projectID, id))
}

// DeleteVolume deletes a detached volume. clusterDelete removes it from the cluster while the row stays
// locked, so no attach can slip in between; the row goes only if clusterDelete succeeds.
func (p *Postgres) DeleteVolume(ctx context.Context, projectID string, id string, clusterDelete func(domain.Volume) error) error {
	return p.deleteVolume(ctx, projectID, id, "", clusterDelete)
}

// DeleteVolumeWithVM deletes a volume marked to go with the VM vmID, attached to it or not. One not marked is refused
// with ErrVolumeAttached while it is attached.
func (p *Postgres) DeleteVolumeWithVM(ctx context.Context, projectID, id, vmID string, clusterDelete func(domain.Volume) error) error {
	return p.deleteVolume(ctx, projectID, id, vmID, clusterDelete)
}

func (p *Postgres) deleteVolume(ctx context.Context, projectID, id, withVM string, clusterDelete func(domain.Volume) error) error {
	tx, end, err := p.beginForCluster(ctx)
	if err != nil {
		return err
	}
	defer end()
	v, err := scanVolume(tx.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id))
	if err != nil {
		return err
	}
	if v.VMID != "" {
		going := false
		if withVM != "" && v.VMID == withVM {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM volumes WHERE id = $1 AND `+goingWithItsVM+`)`, id).Scan(&going); err != nil {
				return err
			}
		}
		if !going {
			return ErrVolumeAttached
		}
	}
	if v.RevertingTo != "" {
		return ErrVolumeReverting
	}
	if withVM != "" && v.VMID == withVM {
		// It goes with its VM, by the VM's own rule: not while a backup of it waits or is copied; one made from a backup
		// once its filling has ended, held or failed, as its volumes' has.
		alone := v
		alone.VMID = ""
		if err := volumeBackedUp(ctx, tx, alone); err != nil {
			return err
		}
		if err := vmBackupWaiting(ctx, tx, v.VMID); err != nil {
			return err
		}
		if err := vmRestoring(ctx, tx, v.VMID, true); err != nil {
			return err
		}
	} else if err := volumeBackedUp(ctx, tx, v); err != nil {
		return err
	}
	if err := clusterDelete(v); err != nil {
		return err
	}
	ctx, cancel := afterCluster(ctx)
	defer cancel()
	if _, err := tx.Exec(ctx, `DELETE FROM volumes WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AttachVolume records a volume as attached to a virtual machine of the same project. Attaching it to the VM
// it is already on succeeds without change.
func (p *Postgres) AttachVolume(ctx context.Context, projectID string, volumeID string, vmID string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Lock the VM first so two attaches to it count each other.
	var locked string
	if err := tx.QueryRow(ctx, `SELECT id FROM virtual_machines WHERE project_id = $1 AND id = $2 AND status <> 'Deleting' FOR UPDATE`, projectID, vmID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := vmBackedUp(ctx, tx, vmID); err != nil {
		return err
	}
	v, err := scanVolume(tx.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, volumeID))
	if err != nil {
		return err
	}
	if v.RevertingTo != "" {
		return ErrVolumeReverting
	}
	if v.RestoreState != "" {
		return ErrVolumeRestoring
	}
	if err := volumeBackedUp(ctx, tx, v); err != nil {
		return err
	}
	if v.VMID == vmID {
		return nil
	}
	if v.VMID != "" {
		return ErrVolumeOtherVM
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM volumes WHERE vm_id = $1`, vmID).Scan(&count); err != nil {
		return err
	}
	if count >= domain.MaxVolumesPerVM {
		return ErrVolumeLimitReached
	}
	if _, err := tx.Exec(ctx, `UPDATE volumes SET vm_id = $2, going_with_vm = NULL WHERE id = $1`, volumeID, vmID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DetachVolume records a volume as detached. Detaching a detached volume succeeds.
// Not while a backup of its VM waits or is copied: the volume is in it.
func (p *Postgres) DetachVolume(ctx context.Context, projectID string, volumeID string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var vmID *string
		if err := tx.QueryRow(ctx, `SELECT vm_id FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, volumeID).Scan(&vmID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrVolumeNotFound
			}
			return err
		}
		if vmID == nil {
			return nil
		}
		if err := vmBackedUp(ctx, tx, *vmID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE volumes SET vm_id = NULL, going_with_vm = NULL WHERE id = $1`, volumeID)
		return err
	})
}

// goingWithItsVM holds for a volume whose VM is being deleted by the delete that marked the volume to go with it.
const goingWithItsVM = `going_with_vm = (SELECT delete_token FROM virtual_machines WHERE id = volumes.vm_id AND status = 'Deleting')`

// KeepVolumeFromVMDelete takes back a volume's mark to go with its VM, so the VM's delete leaves it.
func (p *Postgres) KeepVolumeFromVMDelete(ctx context.Context, projectID, id string) error {
	_, err := p.pool.Exec(ctx, `UPDATE volumes SET going_with_vm = NULL WHERE project_id = $1 AND id = $2`, projectID, id)
	return err
}

// ListVolumesGoingWithVM lists the volumes still attached to a VM that its delete takes with it.
func (p *Postgres) ListVolumesGoingWithVM(ctx context.Context, projectID, vmID string) ([]domain.Volume, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND vm_id = $2 AND `+goingWithItsVM+` ORDER BY name`, projectID, vmID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	volumes := []domain.Volume{}
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, v)
	}
	return volumes, rows.Err()
}
