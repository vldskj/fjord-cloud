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
// stays. The copy's number stays used.
func (p *Postgres) UndoMediaInsert(ctx context.Context, projectID, vmID string, in MediaInsert) error {
	_, err := p.pool.Exec(ctx, `
UPDATE virtual_machines SET media_image_id = NULLIF($4, ''), media_generation = $5
WHERE project_id = $1 AND id = $2 AND media_generation = $3 AND media_image_id IS NOT NULL`,
		projectID, vmID, in.Generation, in.Before.MediaImageID, in.Before.MediaGeneration)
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
