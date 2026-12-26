package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const projectQuotaSchema = `
-- The limits admins set for a project, by domain.QuotaResource. One that is not there is no limit.
ALTER TABLE projects
  ADD COLUMN IF NOT EXISTS quota jsonb NOT NULL DEFAULT '{}';
`

// QuotaError refuses what would take a project over its limits.
type QuotaError struct{ Exceeded []domain.QuotaExcess }

func (e *QuotaError) Error() string {
	parts := make([]string, len(e.Exceeded))
	for i, x := range e.Exceeded {
		parts[i] = fmt.Sprintf("%s: requested %d, used %d, limit %d", x.Resource, x.Requested, x.Used, x.Limit)
	}
	return "over the project's quota; " + strings.Join(parts, "; ")
}

// projectAmounts selects what a project has, in the order of domain.QuotaResources. VMs count also while stopped.
// A Kubernetes cluster counts with the workers it is to have, which come some time after they were asked for, and
// with the one more that an upgrade makes for a while; or with those there are, when some cannot go. A snapshot
// counts with the size of its disk, and an image with the volume it is kept in (domain.ImageCacheBytes), which is deleted when
// the image fails. id is an SQL expression.
func projectAmounts(id string) string {
	workers := `(SELECT k.cpu, k.memory_bytes, k.root_disk_bytes, GREATEST(
      (SELECT count(*) FROM kubernetes_workers w WHERE w.cluster_id = k.id),
      CASE WHEN k.deleting OR k.worker_count = 0 THEN 0 ELSE k.worker_count
        + (EXISTS (SELECT 1 FROM kubernetes_workers w WHERE w.cluster_id = k.id AND w.deleting_at IS NULL AND w.version <> k.version))::int
      END) AS n
    FROM kubernetes_clusters k WHERE k.project_id = ` + id + `) k`
	sum := func(what, from string) string { return `(SELECT COALESCE(sum(` + what + `), 0) FROM ` + from + `)` }
	of := func(table string) string { return table + ` WHERE project_id = ` + id }
	imageBytes := `ceil(COALESCE(min_root_disk_bytes, floor(virtual_size_bytes / 0.945) + 1) / 1073741824.0) * 1073741824`
	amounts := map[domain.QuotaResource]string{
		domain.QuotaCPUMillis:          sum("cpu", of("virtual_machines")) + ` * 1000 + ` + sum("cpu_millis", of("containers")) + ` + ` + sum("k.cpu * k.n", workers) + ` * 1000`,
		domain.QuotaMemoryBytes:        sum("memory_bytes", of("virtual_machines")) + ` + ` + sum("memory_bytes", of("containers")) + ` + ` + sum("k.memory_bytes * k.n", workers),
		domain.QuotaDiskBytes:          sum("root_disk_bytes", of("virtual_machines")) + ` + ` + sum("size_bytes", of("volumes")) + ` + ` + sum("k.root_disk_bytes * k.n", workers),
		domain.QuotaVMs:                sum("1", of("virtual_machines")),
		domain.QuotaContainers:         sum("1", of("containers")),
		domain.QuotaKubernetesClusters: sum("1", of("kubernetes_clusters")),
		domain.QuotaKubernetesWorkers:  sum("k.n", workers),
		domain.QuotaSnapshots:          sum("1", of("snapshots")),
		domain.QuotaSnapshotBytes:      sum("size_bytes", of("snapshots")),
		domain.QuotaImageBytes:         sum(imageBytes, of("images")+` AND cache_volume <> '' AND cache_status <> 'Failed'`),
		domain.QuotaFloatingIPs:        sum("1", of("floating_ips")),
	}
	columns := make([]string, len(domain.QuotaResources))
	for i, r := range domain.QuotaResources {
		columns[i] = `(` + amounts[r] + `)::bigint`
	}
	return strings.Join(columns, ",\n  ")
}

// amountScan has a place for each column of projectAmounts.
type amountScan []int64

func newAmountScan() amountScan { return make(amountScan, len(domain.QuotaResources)) }

func (a amountScan) into() []any {
	to := make([]any, len(a))
	for i := range a {
		to[i] = &a[i]
	}
	return to
}

func (a amountScan) amounts() domain.ProjectAmounts {
	m := make(domain.ProjectAmounts, len(a))
	for i, r := range domain.QuotaResources {
		m[r] = a[i]
	}
	return m
}

func readProjectAmounts(ctx context.Context, q queryer, projectID string) (domain.ProjectAmounts, error) {
	a := newAmountScan()
	err := q.QueryRow(ctx, `SELECT `+projectAmounts("$1"), projectID).Scan(a.into()...)
	return a.amounts(), err
}

func (p *Postgres) GetProjectUsage(ctx context.Context, projectID string) (domain.ProjectUsage, error) {
	var u domain.ProjectUsage
	err := p.pool.QueryRow(ctx, `SELECT quota FROM projects WHERE id = $1`, projectID).Scan(&u.Quota)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	if err == nil {
		u.Usage, err = readProjectAmounts(ctx, p.pool, projectID)
	}
	return u, err
}

// quotaCheck compares what a project had before a change with what it has after.
type quotaCheck struct {
	projectID     string
	quota, before domain.ProjectAmounts
}

// beginQuota starts a transaction that gives a project more. It comes before every other lock and holds the project
// until the end, so that of two such changes at once the second counts what the first made. Other changes go on:
// a reference to the project does not wait for this lock.
func beginQuota(ctx context.Context, tx pgx.Tx, projectID string) (quotaCheck, error) {
	c := quotaCheck{projectID: projectID}
	err := tx.QueryRow(ctx, `SELECT quota FROM projects WHERE id = $1 FOR NO KEY UPDATE`, projectID).Scan(&c.quota)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil // what is made next says so
	}
	if err == nil && len(c.quota) > 0 {
		c.before, err = readProjectAmounts(ctx, tx, projectID)
	}
	return c, err
}

// check comes last, when the transaction has made its changes.
func (c quotaCheck) check(ctx context.Context, tx pgx.Tx) error {
	if len(c.quota) == 0 {
		return nil
	}
	after, err := readProjectAmounts(ctx, tx, c.projectID)
	if err != nil {
		return err
	}
	if over := c.quota.Excess(c.before, after); len(over) > 0 {
		return &QuotaError{over}
	}
	return nil
}

// inQuota runs a change that gives a project more, and undoes it when that is over a limit.
func inQuota[T any](ctx context.Context, p *Postgres, projectID string, change func(tx pgx.Tx) (T, error)) (T, error) {
	var made, none T
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		quota, err := beginQuota(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if made, err = change(tx); err != nil {
			return err
		}
		return quota.check(ctx, tx)
	})
	if err != nil {
		return none, err
	}
	return made, nil
}

// CheckProjectQuota says whether a project has room for more, before something is made that would be made in vain. It
// holds nothing: what is made is checked again.
func (p *Postgres) CheckProjectQuota(ctx context.Context, projectID string, more domain.ProjectAmounts) error {
	u, err := p.GetProjectUsage(ctx, projectID)
	if err != nil {
		return err
	}
	after := domain.ProjectAmounts{}
	for r, n := range u.Usage {
		after[r] = n + more[r]
	}
	if over := u.Quota.Excess(u.Usage, after); len(over) > 0 {
		return &QuotaError{over}
	}
	return nil
}

// CheckVirtualMachineQuota is CheckProjectQuota for a VM together with the new volumes made before it. A size that is
// not valid is left to CreateVirtualMachine.
func (p *Postgres) CheckVirtualMachineQuota(ctx context.Context, projectID string, input domain.CreateVirtualMachineInput, volumes []domain.CreateVolumeInput) error {
	size, err := resolveVirtualMachineSize(ctx, p.pool, strings.TrimSpace(input.MachineTypeID), input.Custom)
	if err != nil {
		return nil
	}
	disk := size.RootDiskBytes
	for _, v := range volumes {
		disk += int64(v.SizeGiB) << 30
	}
	return p.CheckProjectQuota(ctx, projectID, domain.ProjectAmounts{domain.QuotaVMs: 1, domain.QuotaCPUMillis: int64(size.CPU) * 1000,
		domain.QuotaMemoryBytes: size.MemoryBytes, domain.QuotaDiskBytes: disk})
}
