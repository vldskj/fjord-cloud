package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// vmUsageSchema: a round without a row of a VM means that it was off, and no round that nobody looked.
//
// There is no foreign key to the VM: it would make every round wait while one VM is being deleted, which keeps its row
// locked for as long as the cluster takes. What is left of a deleted VM is not shown and goes after VMUsageKept.
//
// The rows are measurements: scripts/db-tables.sh leaves such tables out, as a version that does not know them may run
// whatever is in them, and the backups leave out what is in them.
const vmUsageSchema = `
CREATE TABLE IF NOT EXISTS vm_usage ( -- measurements
  vm_id text NOT NULL,
  at timestamptz NOT NULL,
  started_at timestamptz NOT NULL,
  vcpus int NOT NULL,
  cpu_ns bigint,
  memory_used bigint,
  disk_read bigint,
  disk_written bigint,
  net_received bigint,
  net_sent bigint,
  PRIMARY KEY (vm_id, at)
);
ALTER TABLE vm_usage ADD COLUMN IF NOT EXISTS counted_at timestamptz;
CREATE TABLE IF NOT EXISTS vm_usage_rounds ( -- measurements
  at timestamptz PRIMARY KEY
);
`

// vmUsageWait is how long PostgreSQL may work on one statement about the use of VMs. The caller bounds the whole.
const vmUsageWait = `SET LOCAL statement_timeout = '10s'`

// SaveVMUsage writes what a round at at found, in one short transaction on one connection. samples are those of the VMs
// that run; what is not a VM of ours is left out, and so is one that was started before our VM of that name was made.
// The guest itself tells how much memory it uses, so more than it was given is taken as not told.
func (p *Postgres) SaveVMUsage(ctx context.Context, at time.Time, samples []domain.VMUsageSample) error {
	n := len(samples)
	ids, started, vcpus, counted := make([]string, n), make([]time.Time, n), make([]int, n), make([]*time.Time, n)
	var counts [6][]*int64
	for i := range counts {
		counts[i] = make([]*int64, n)
	}
	for i, s := range samples {
		ids[i], started[i], vcpus[i], counted[i] = s.VMID, s.StartedAt, s.VCPUs, s.CountedAt
		for j, count := range []*int64{s.CPUNanos, s.MemoryUsed, s.DiskRead, s.DiskWritten, s.NetReceived, s.NetSent} {
			counts[j][i] = count
		}
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		// Not waiting for the disk loses the last second when PostgreSQL crashes, which a graph can do without.
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		batch.Queue(`INSERT INTO vm_usage_rounds (at) VALUES ($1)`, at)
		batch.Queue(`
INSERT INTO vm_usage (vm_id, at, started_at, vcpus, counted_at, cpu_ns, memory_used, disk_read, disk_written, net_received, net_sent)
SELECT u.vm_id, $1, u.started_at, u.vcpus, u.counted_at, u.cpu_ns, CASE WHEN u.memory_used <= v.memory_bytes THEN u.memory_used END, u.disk_read, u.disk_written, u.net_received, u.net_sent
FROM unnest($2::text[], $3::timestamptz[], $4::int[], $5::bigint[], $6::bigint[], $7::bigint[], $8::bigint[], $9::bigint[], $10::bigint[], $11::timestamptz[])
  AS u (vm_id, started_at, vcpus, cpu_ns, memory_used, disk_read, disk_written, net_received, net_sent, counted_at)
JOIN virtual_machines v ON v.id = u.vm_id AND u.started_at > v.created_at - interval '1 minute' -- their clocks may differ`,
			at, ids, started, vcpus, counts[0], counts[1], counts[2], counts[3], counts[4], counts[5], counted)
		return tx.SendBatch(ctx, batch).Close()
	})
}

// ListVMUsage returns what the rounds since since found of a VM of a project, in order. There are none for a VM that
// the project does not have, and none from before it was made, which are of an earlier one of its name.
func (p *Postgres) ListVMUsage(ctx context.Context, projectID, vmID string, since time.Time) ([]domain.VMUsageReading, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.VMUsageReading, error) {
		var r domain.VMUsageReading
		var started *time.Time
		var vcpus *int
		s := domain.VMUsageSample{VMID: vmID}
		err := row.Scan(&r.At, &started, &vcpus, &s.CountedAt, &s.CPUNanos, &s.MemoryUsed, &s.DiskRead, &s.DiskWritten, &s.NetReceived, &s.NetSent)
		if started != nil && vcpus != nil {
			s.StartedAt, s.VCPUs = *started, *vcpus
			r.Sample = &s
		}
		return r, err
	}, `
SELECT r.at, u.started_at, u.vcpus, u.counted_at, u.cpu_ns, u.memory_used, u.disk_read, u.disk_written, u.net_received, u.net_sent
FROM virtual_machines v
JOIN vm_usage_rounds r ON r.at >= greatest($3, v.created_at)
LEFT JOIN vm_usage u ON u.vm_id = v.id AND u.at = r.at
WHERE v.project_id = $1 AND v.id = $2
ORDER BY r.at`, projectID, vmID, since)
}

// DeleteOldVMUsage deletes what is from before before.
func (p *Postgres) DeleteOldVMUsage(ctx context.Context, before time.Time) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		batch := &pgx.Batch{}
		batch.Queue(vmUsageWait)
		batch.Queue(`SET LOCAL synchronous_commit = off`)
		batch.Queue(`DELETE FROM vm_usage WHERE at < $1`, before)
		batch.Queue(`DELETE FROM vm_usage_rounds WHERE at < $1`, before)
		return tx.SendBatch(ctx, batch).Close()
	})
}
