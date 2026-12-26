package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// ErrVolumeNotLarger is returned when a volume is asked to grow to its size or less: a disk never shrinks.
var ErrVolumeNotLarger = errors.New("the new size must be larger than the volume's size")

// GrowVolume records a volume's larger size, checked against its project's limits in the same transaction. The
// cluster is asked for the size after this commits; until its disk has it, the volume is growing, and what failed
// to ask is asked again (ListAllVolumes).
func (p *Postgres) GrowVolume(ctx context.Context, projectID string, id string, sizeBytes int64) (domain.Volume, error) {
	if sizeBytes > int64(domain.VolumeMaxGiB)<<30 {
		return domain.Volume{}, ErrVolumeSizeOutOfRange
	}
	return inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Volume, error) {
		v, err := scanVolume(tx.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id))
		if err != nil {
			return domain.Volume{}, err
		}
		if v.RevertingTo != "" {
			return domain.Volume{}, ErrVolumeReverting
		}
		if sizeBytes <= v.SizeBytes {
			return domain.Volume{}, ErrVolumeNotLarger
		}
		return scanVolume(tx.QueryRow(ctx, `UPDATE volumes SET size_bytes = $2 WHERE id = $1 RETURNING `+volumeSelectColumns, id, sizeBytes))
	})
}

// ListAllVolumes returns every project's volumes.
func (p *Postgres) ListAllVolumes(ctx context.Context) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `ORDER BY created_at, id`)
}
