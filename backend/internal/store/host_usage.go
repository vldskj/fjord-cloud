package store

import (
	"context"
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
-- What versions before storage_readings wrote, and still write when one comes back. Nothing reads it any more.
CREATE TABLE IF NOT EXISTS storage_usage ( -- measurements
  at timestamptz PRIMARY KEY,
  used bigint NOT NULL,
  total bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS storage_readings ( -- measurements
  storage text NOT NULL,
  at timestamptz NOT NULL,
  used bigint NOT NULL,
  total bigint NOT NULL,
  PRIMARY KEY (storage, at)
);
CREATE TABLE IF NOT EXISTS storage_answers ( -- measurements
  storage text NOT NULL,
  at timestamptz NOT NULL,
  answered boolean NOT NULL,
  PRIMARY KEY (storage, at)
);
`

// SaveHostUsage writes what a round at at found of the hosts, and of the storages that are known.
func (p *Postgres) SaveHostUsage(ctx context.Context, at time.Time, samples []domain.HostUsageSample, storages []domain.StorageUsage) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		for _, s := range samples {
			batch.Queue(`
INSERT INTO host_usage (host, at, answered, cores, counted_at, cpu_ns, memory_used, memory_total, disk_used, disk_total)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, s.Host, at, s.Answered, s.Cores, s.CountedAt, s.CPUNanos, s.MemoryUsed, s.MemoryTotal, s.DiskUsed, s.DiskTotal)
		}
		for _, storage := range storages {
			batch.Queue(`INSERT INTO storage_readings (storage, at, used, total) VALUES ($1, $2, $3, $4)`, storage.Storage, at, storage.UsedBytes, storage.TotalBytes)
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
