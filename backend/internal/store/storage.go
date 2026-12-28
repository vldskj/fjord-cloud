package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// SaveStorageAnswers writes down which storages answered at at, by name.
func (p *Postgres) SaveStorageAnswers(ctx context.Context, at time.Time, answered map[string]bool) error {
	return p.storageBatch(ctx, func(batch *pgx.Batch) {
		for storage, answered := range answered {
			batch.Queue(`INSERT INTO storage_answers (storage, at, answered) VALUES ($1, $2, $3)`, storage, at, answered)
		}
	})
}

// DeleteOldStorageUsage deletes how full the storages were, and whether they answered, before before.
func (p *Postgres) DeleteOldStorageUsage(ctx context.Context, before time.Time) error {
	return p.storageBatch(ctx, func(batch *pgx.Batch) {
		batch.Queue(`DELETE FROM storage_usage WHERE at < $1`, before)
		batch.Queue(`DELETE FROM storage_readings WHERE at < $1`, before)
		// The last answer of each stays: without it, one that is gone for longer would be taken for one that never answered.
		batch.Queue(`
DELETE FROM storage_answers a WHERE at < $1
  AND NOT (answered AND at = (SELECT max(at) FROM storage_answers b WHERE b.storage = a.storage AND b.answered))`, before)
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

// ListStorageUsage returns how full a storage was since since, in order.
func (p *Postgres) ListStorageUsage(ctx context.Context, storage string, since time.Time) ([]domain.StorageUsage, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.StorageUsage, error) {
		var u domain.StorageUsage
		err := row.Scan(&u.Storage, &u.At, &u.UsedBytes, &u.TotalBytes)
		return u, err
	}, `SELECT storage, at, used, total FROM storage_readings WHERE storage = $1 AND at >= $2 ORDER BY at`, storage, since)
}

// LastStorageUsage returns the last that is known of each storage, by name.
func (p *Postgres) LastStorageUsage(ctx context.Context) (map[string]domain.StorageUsage, error) {
	last, err := queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.StorageUsage, error) {
		var u domain.StorageUsage
		err := row.Scan(&u.Storage, &u.At, &u.UsedBytes, &u.TotalBytes)
		return u, err
	}, `SELECT DISTINCT ON (storage) storage, at, used, total FROM storage_readings ORDER BY storage, at DESC`)
	usage := map[string]domain.StorageUsage{}
	for _, u := range last {
		usage[u.Storage] = u
	}
	return usage, err
}

// ListStorageAnswers returns whether a storage answered since since, in order.
func (p *Postgres) ListStorageAnswers(ctx context.Context, storage string, since time.Time) ([]domain.StorageAnswer, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.StorageAnswer, error) {
		var a domain.StorageAnswer
		err := row.Scan(&a.At, &a.Answered)
		return a, err
	}, `SELECT at, answered FROM storage_answers WHERE storage = $1 AND at >= $2 ORDER BY at`, storage, since)
}

// StorageSilences returns how long the storages have not answered that do not, by name. One that never did is not
// silent: it may be out of the API's reach and well. Only the rounds that came one after the other count: while the API is
// off nobody asks.
func (p *Postgres) StorageSilences(ctx context.Context) (map[string]domain.StorageSilence, error) {
	silences := map[string]domain.StorageSilence{}
	_, err := queryAll(ctx, p.pool, func(row pgx.CollectableRow) (struct{}, error) {
		var storage string
		var s domain.StorageSilence
		err := row.Scan(&storage, &s.Times, &s.First, &s.Last)
		silences[storage] = s
		return struct{}{}, err
	}, `
SELECT storage, count(*), min(at), max(at) FROM (
  SELECT storage, at, sum(apart::int) OVER (PARTITION BY storage ORDER BY at DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS later
  FROM (
    SELECT a.storage, a.at, COALESCE(a.at - lag(a.at) OVER (PARTITION BY a.storage ORDER BY a.at) > $1, false) AS apart
    FROM storage_answers a
    JOIN (SELECT storage, max(at) AS at FROM storage_answers WHERE answered GROUP BY storage) heard ON heard.storage = a.storage AND a.at > heard.at
  ) missed
) runs
WHERE COALESCE(later, 0) = 0
GROUP BY storage`, domain.StorageAnswerGap)
	return silences, err
}

// StorageAllocation returns what each project was given of the storage of VMs' disks, as its quota counts it, most first, and what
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
