package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// MediaInsert is an ISO recorded in a VM's own CD-ROM drive before its copy is made: Generation numbers the copy, and
// Before is the VM as it was, to put back when the copy cannot be made.
type MediaInsert struct {
	Before     domain.VirtualMachine
	Image      domain.Image
	Generation int
}

// InsertMedia records an ISO in a VM's drive with the next copy number, in place of any there, within the project's
// disk quota. The image is a ready ISO the project may use, held until it is taken out. ErrNotFound when the VM is not
// there.
func (p *Postgres) InsertMedia(ctx context.Context, projectID, vmID, imageID string) (MediaInsert, error) {
	return inQuota(ctx, p, projectID, func(tx pgx.Tx) (MediaInsert, error) {
		var in MediaInsert
		vm, err := scanVirtualMachine(tx.QueryRow(ctx, `SELECT `+vmSelectColumns+` FROM virtual_machines WHERE project_id = $1 AND id = $2 FOR UPDATE`,
			projectID, vmID))
		if errors.Is(err, pgx.ErrNoRows) {
			return in, ErrNotFound
		}
		if err != nil {
			return in, err
		}
		image, err := imageForVM(ctx, tx, projectID, imageID)
		if err != nil {
			return in, err
		}
		iso, err := readyISO(image)
		if err != nil {
			return in, err
		}
		in = MediaInsert{Before: vm, Image: *iso, Generation: vm.MediaNewest + 1}
		_, err = tx.Exec(ctx, `UPDATE virtual_machines SET media_image_id = $3, media_generation = $4, media_newest = $4 WHERE project_id = $1 AND id = $2`,
			projectID, vmID, imageID, in.Generation)
		return in, err
	})
}

// UndoMediaInsert puts back what a VM's drive held before an insert whose copy could not be made. A change made since
// stays. The copy's number stays used; with inTheWay, a disk not made here had that name, and its number is kept apart
// so that it is neither taken for an old copy nor deleted with the VM.
func (p *Postgres) UndoMediaInsert(ctx context.Context, projectID, vmID string, in MediaInsert, inTheWay bool) error {
	_, err := p.pool.Exec(ctx, `
UPDATE virtual_machines SET
  media_image_id = CASE WHEN media_generation = $3 AND media_image_id IS NOT NULL THEN NULLIF($4, '') ELSE media_image_id END,
  media_generation = CASE WHEN media_generation = $3 AND media_image_id IS NOT NULL THEN $5 ELSE media_generation END,
  media_left = CASE WHEN $6 AND NOT $3 = ANY(media_left) THEN array_append(media_left, $3) ELSE media_left END
WHERE project_id = $1 AND id = $2`,
		projectID, vmID, in.Generation, in.Before.MediaImageID, in.Before.MediaGeneration, inTheWay)
	return err
}

// MarkMediaCleared records that the cluster has no copy left, as read found it, up to read.MediaClearable(): below the
// copy in its drive, or the newest when it is empty. Nothing changes when the drive changed since the VM was read.
func (p *Postgres) MarkMediaCleared(ctx context.Context, read domain.VirtualMachine) error {
	_, err := p.pool.Exec(ctx, `
UPDATE virtual_machines SET media_cleared = $6
WHERE project_id = $1 AND id = $2 AND media_newest = $3 AND COALESCE(media_image_id, '') = $4 AND media_generation = $5`,
		read.ProjectID, read.ID, read.MediaNewest, read.MediaImageID, read.MediaGeneration, read.MediaClearable())
	return err
}

// EjectMedia records that a VM's drive is empty. ErrNotFound when the VM is not there.
func (p *Postgres) EjectMedia(ctx context.Context, projectID, vmID string) error {
	tag, err := p.pool.Exec(ctx, `UPDATE virtual_machines SET media_image_id = NULL WHERE project_id = $1 AND id = $2`, projectID, vmID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListVMsWithMediaCopies lists the VMs of every project whose drive may have old copies to clear, as an insert looks
// for them: not all old ones are known gone, or an insert beside the ISO in the drive failed. A VM being deleted is not: its delete takes its copies.
func (p *Postgres) ListVMsWithMediaCopies(ctx context.Context) ([]domain.VirtualMachine, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+vmSelectColumns+` FROM virtual_machines
WHERE (media_cleared < CASE WHEN media_image_id IS NULL THEN media_newest ELSE LEAST(media_generation - 1, media_newest) END
    OR media_image_id IS NOT NULL AND media_newest > media_generation)
  AND status <> $1 ORDER BY id`, domain.VirtualMachineDeleting)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vms []domain.VirtualMachine
	for rows.Next() {
		vm, err := scanVirtualMachine(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}
