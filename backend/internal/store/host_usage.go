package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// hostUsageSchema: measurements like those of vmUsageSchema, for which see there.
const hostUsageSchema = `
CREATE TABLE IF NOT EXISTS host_usage ( -- measurements
  host text NOT NULL,
  at timestamptz NOT NULL,
  answered boolean NOT NULL,
  cores bigint NOT NULL,
  cpu_ns bigint,
  memory_used bigint,
  memory_total bigint,
  disk_used bigint,
  disk_total bigint,
  PRIMARY KEY (host, at)
);
ALTER TABLE host_usage ADD COLUMN IF NOT EXISTS counted_at timestamptz;
CREATE TABLE IF NOT EXISTS storage_usage ( -- measurements
  at timestamptz PRIMARY KEY,
  used bigint NOT NULL,
  total bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS storage_answers ( -- measurements
  at timestamptz PRIMARY KEY,
  answered boolean NOT NULL
);
`

// SaveHostUsage writes what a round at at found of the hosts, and of the storage when that is known.
func (p *Postgres) SaveHostUsage(ctx context.Context, at time.Time, samples []domain.HostUsageSample, storage *domain.StorageUsage) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		for _, s := range samples {
			batch.Queue(`
INSERT INTO host_usage (host, at, answered, cores, counted_at, cpu_ns, memory_used, memory_total, disk_used, disk_total)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, s.Host, at, s.Answered, s.Cores, s.CountedAt, s.CPUNanos, s.MemoryUsed, s.MemoryTotal, s.DiskUsed, s.DiskTotal)
		}
		if storage != nil {
			batch.Queue(`INSERT INTO storage_usage (at, used, total) VALUES ($1, $2, $3)`, at, storage.UsedBytes, storage.TotalBytes)
		}
		return tx.SendBatch(ctx, batch).Close()
	})
}

// ListHostUsage returns what the rounds since since found of a host, or of all when host is empty, in order.
func (p *Postgres) ListHostUsage(ctx context.Context, host string, since time.Time) ([]domain.HostUsageReading, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.HostUsageReading, error) {
		var r domain.HostUsageReading
		err := row.Scan(&r.Host, &r.At, &r.Answered, &r.Cores, &r.CountedAt, &r.CPUNanos, &r.MemoryUsed, &r.MemoryTotal, &r.DiskUsed, &r.DiskTotal)
		return r, err
	}, `
SELECT host, at, answered, cores, counted_at, cpu_ns, memory_used, memory_total, disk_used, disk_total
FROM host_usage
WHERE ($1 = '' OR host = $1) AND at >= $2
ORDER BY host, at`, host, since)
}

// LastStorageUsage returns the last that is known of the storage, or nil.
func (p *Postgres) LastStorageUsage(ctx context.Context) (*domain.StorageUsage, error) {
	var s domain.StorageUsage
	err := p.pool.QueryRow(ctx, `SELECT at, used, total FROM storage_usage ORDER BY at DESC LIMIT 1`).Scan(&s.At, &s.UsedBytes, &s.TotalBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteOldHostUsage deletes what hosts used before before.
func (p *Postgres) DeleteOldHostUsage(ctx context.Context, before time.Time) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		batch.Queue(`DELETE FROM host_usage WHERE at < $1`, before)
		return tx.SendBatch(ctx, batch).Close()
	})
}
