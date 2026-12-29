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

// imageVolumeBytes is domain.ImageCacheBytes of an image i, and 1 GiB when its size is not known.
const imageVolumeBytes = `COALESCE(ceil(COALESCE(i.min_root_disk_bytes, floor(i.virtual_size_bytes / 0.945) + 1) / 1073741824.0) * 1073741824, 1073741824)`

// projectAmounts selects what a project has, in the order of domain.QuotaResources. VMs count also while stopped.
// A Kubernetes cluster counts with the workers it is to have, which come some time after they were asked for, or with
// those that stay when they are more, and with those that are leaving, as new ones do not wait for them. An upgrade
// has one more for a while, but adds it only when none is leaving. A snapshot
// and a backup count with the size of their disk, and an image with the volume it is kept in (domain.ImageCacheBytes), which is deleted when
// the image fails. A VM also has a copy of each ISO in its CD-ROMs, which counts as disk until it is taken out. id is an
// SQL expression.
func projectAmounts(id string) string {
	workers, sum, of, storage := quotaWorkers(id), sumOf, ofProject(id), storageAmounts(id)
	amounts := map[domain.QuotaResource]string{
		domain.QuotaCPUMillis:          sum("cpu", of("virtual_machines")) + ` * 1000 + ` + sum("cpu_millis", of("containers")) + ` + ` + sum("k.cpu * k.n", workers) + ` * 1000`,
		domain.QuotaMemoryBytes:        sum("memory_bytes", of("virtual_machines")) + ` + ` + sum("memory_bytes", of("containers")) + ` + ` + sum("k.memory_bytes * k.n", workers),
		domain.QuotaDiskBytes:          storage.rootDisks + ` + ` + storage.volumes,
		domain.QuotaVMs:                sum("1", of("virtual_machines")),
		domain.QuotaContainers:         sum("1", of("containers")),
		domain.QuotaKubernetesClusters: sum("1", of("kubernetes_clusters")),
		domain.QuotaKubernetesWorkers:  sum("k.n", workers),
		domain.QuotaSnapshots:          sum("1", of("snapshots")),
		domain.QuotaSnapshotBytes:      storage.snapshots,
		domain.QuotaImageBytes:         storage.images,
		domain.QuotaFloatingIPs:        sum("1", of("floating_ips")),
		domain.QuotaBackups:            sum("1", of("backups")),
		domain.QuotaBackupBytes:        sum("size_bytes", of("backups")),
	}
	columns := make([]string, len(domain.QuotaResources))
	for i, r := range domain.QuotaResources {
		columns[i] = `(` + amounts[r] + `)::bigint`
	}
	return strings.Join(columns, ",\n  ")
}

func sumOf(what, from string) string {
	return `(SELECT COALESCE(sum(` + what + `), 0) FROM ` + from + `)`
}

func ofProject(id string) func(table string) string {
	return func(table string) string { return table + ` WHERE project_id = ` + id }
}

// quotaWorkers is a table k of a project's clusters with n, how many workers each counts with.
func quotaWorkers(id string) string {
	return `(SELECT k.cpu, k.memory_bytes, k.root_disk_bytes, w.leaving + GREATEST(w.staying,
      CASE WHEN k.deleting OR k.worker_count = 0 THEN 0 ELSE k.worker_count + (w.old AND w.leaving = 0)::int END) AS n
    FROM kubernetes_clusters k CROSS JOIN LATERAL (
      SELECT count(*) FILTER (WHERE w.deleting_at IS NOT NULL) AS leaving, count(*) FILTER (WHERE w.deleting_at IS NULL) AS staying,
        COALESCE(bool_or(w.deleting_at IS NULL AND w.version <> k.version), false) AS old
      FROM kubernetes_workers w WHERE w.cluster_id = k.id) w
    WHERE k.project_id = ` + id + `) k`
}

// imagesKept are the images i that have a volume.
const imagesKept = `images i WHERE i.cache_volume <> '' AND i.cache_status <> 'Failed' AND `

// storageSQL has the sums that are domain.StorageAmounts, each an SQL expression.
type storageSQL struct{ rootDisks, volumes, images, snapshots string }

func storageAmounts(id string) storageSQL {
	of := ofProject(id)
	// One row a CD-ROM: the same ISO in two of a VM's CD-ROMs is copied twice.
	cdroms := `(SELECT CASE WHEN v.install_iso_attached THEN v.image_id END AS iso FROM virtual_machines v WHERE v.project_id = ` + id + `
    UNION ALL SELECT v.driver_iso_image_id FROM virtual_machines v WHERE v.project_id = ` + id + `
    UNION ALL SELECT v.media_image_id FROM virtual_machines v WHERE v.project_id = ` + id + `) c JOIN images i ON i.id = c.iso`
	return storageSQL{
		rootDisks: sumOf("root_disk_bytes", of("virtual_machines")) + ` + ` + sumOf(imageVolumeBytes, cdroms) + ` + ` + sumOf("k.root_disk_bytes * k.n", quotaWorkers(id)),
		volumes:   sumOf("size_bytes", of("volumes")),
		images:    sumOf(imageVolumeBytes, imagesKept+`i.project_id = `+id),
		snapshots: sumOf("size_bytes", of("snapshots")),
	}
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
	if boot := input.Boot; boot != nil {
		var isos int64
		if err := p.pool.QueryRow(ctx, `SELECT COALESCE(sum(`+imageVolumeBytes+`), 0)::bigint FROM images i WHERE i.id = ANY($1) AND (i.project_id = $2 OR i.scope = 'public')`,
			[]string{strings.TrimSpace(boot.ISO), strings.TrimSpace(boot.DriverISO)}, projectID).Scan(&isos); err != nil {
			return err
		}
		disk += isos
	}
	for _, v := range volumes {
		disk += int64(v.SizeGiB) << 30
	}
	return p.CheckProjectQuota(ctx, projectID, domain.ProjectAmounts{domain.QuotaVMs: 1, domain.QuotaCPUMillis: int64(size.CPU) * 1000,
		domain.QuotaMemoryBytes: size.MemoryBytes, domain.QuotaDiskBytes: disk})
}
