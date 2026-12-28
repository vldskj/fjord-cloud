package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// SaveStorageAnswer writes down whether the storage answered at at.
func (p *Postgres) SaveStorageAnswer(ctx context.Context, at time.Time, answered bool) error {
	return p.storageBatch(ctx, func(batch *pgx.Batch) {
		batch.Queue(`INSERT INTO storage_answers (at, answered) VALUES ($1, $2)`, at, answered)
	})
}

// DeleteOldStorageUsage deletes how full the storage was, and whether it answered, before before.
func (p *Postgres) DeleteOldStorageUsage(ctx context.Context, before time.Time) error {
	return p.storageBatch(ctx, func(batch *pgx.Batch) {
		batch.Queue(`DELETE FROM storage_usage WHERE at < $1`, before)
		batch.Queue(`DELETE FROM storage_answers WHERE at < $1`, before)
	})
}

func (p *Postgres) storageBatch(ctx context.Context, fill func(*pgx.Batch)) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		fill(batch)
		return tx.SendBatch(ctx, batch).Close()
	})
}

// ListStorageUsage returns how full the storage was since since, in order.
func (p *Postgres) ListStorageUsage(ctx context.Context, since time.Time) ([]domain.StorageUsage, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.StorageUsage, error) {
		var u domain.StorageUsage
		err := row.Scan(&u.At, &u.UsedBytes, &u.TotalBytes)
		return u, err
	}, `SELECT at, used, total FROM storage_usage WHERE at >= $1 ORDER BY at`, since)
}

// ListStorageAnswers returns whether the storage answered since since, in order.
func (p *Postgres) ListStorageAnswers(ctx context.Context, since time.Time) ([]domain.StorageAnswer, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.StorageAnswer, error) {
		var a domain.StorageAnswer
		err := row.Scan(&a.At, &a.Answered)
		return a, err
	}, `SELECT at, answered FROM storage_answers WHERE at >= $1 ORDER BY at`, since)
}

// StorageSilence returns how long the storage has not answered. One that never did is not silent: it may be out of the
// API's reach and well.
func (p *Postgres) StorageSilence(ctx context.Context) (domain.StorageSilence, error) {
	var s domain.StorageSilence
	var first, last *time.Time
	err := p.pool.QueryRow(ctx, `
SELECT count(*), min(at), max(at) FROM storage_answers
WHERE at > (SELECT max(at) FROM storage_answers WHERE answered)`).Scan(&s.Times, &first, &last)
	if err == nil && s.Times > 0 {
		s.First, s.Last = *first, *last
	}
	return s, err
}

// StorageAllocation returns what each project was given of the storage, as its quota counts it, most first, and what
// the public images have, which are of no project.
func (p *Postgres) StorageAllocation(ctx context.Context) (projects []domain.ProjectStorage, publicImageBytes int64, err error) {
	err = pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		s := storageAmounts("p.id")
		projects, err = queryAll(ctx, tx, func(row pgx.CollectableRow) (domain.ProjectStorage, error) {
			var a domain.ProjectStorage
			err := row.Scan(&a.ProjectID, &a.ProjectName, &a.RootDiskBytes, &a.VolumeBytes, &a.ImageBytes, &a.SnapshotBytes)
			return a, err
		}, `
SELECT id, name, roots, volumes, images, snapshots FROM (
  SELECT p.id, p.name, (`+s.rootDisks+`)::bigint AS roots, `+s.volumes+`::bigint AS volumes, `+s.images+`::bigint AS images, `+s.snapshots+`::bigint AS snapshots
  FROM projects p) a
ORDER BY roots + volumes + images + snapshots DESC, name, id`)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT `+sumOf(imageVolumeBytes, imagesKept+`i.project_id IS NULL`)+`::bigint`).Scan(&publicImageBytes)
	})
	return projects, publicImageBytes, err
}
