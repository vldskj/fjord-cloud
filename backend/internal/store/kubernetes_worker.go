package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const kubernetesWorkerSchema = `
CREATE TABLE IF NOT EXISTS kubernetes_workers (
  id text PRIMARY KEY,
  -- No cascade: the VMs go before the cluster.
  cluster_id text NOT NULL REFERENCES kubernetes_clusters(id),
  version text NOT NULL,
  joined boolean NOT NULL DEFAULT false,
  ready boolean NOT NULL DEFAULT false,
  -- Only versions before the loop kept this itself read it.
  not_ready_since timestamptz,
  deleting_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE kubernetes_workers
  ADD COLUMN IF NOT EXISTS replacing boolean NOT NULL DEFAULT false;
CREATE INDEX IF NOT EXISTS kubernetes_workers_cluster ON kubernetes_workers (cluster_id);
`

var (
	ErrKubernetesWorkerNotFound = errors.New("the worker was not found")
	ErrKubernetesWorkerLeaving  = errors.New("the worker is being deleted")
	ErrKubernetesWorkerCreating = errors.New("the worker is still being created")
)

type kubernetesWorkerRow struct {
	clusterID string
	worker    domain.KubernetesWorker
}

func scanKubernetesWorker(row pgx.CollectableRow) (kubernetesWorkerRow, error) {
	var r kubernetesWorkerRow
	w := &r.worker
	var deletingAt *time.Time
	err := row.Scan(&r.clusterID, &w.ID, &w.Version, &w.Joined, &w.Ready, &w.Replacing, &deletingAt, &w.CreatedAt)
	if deletingAt != nil {
		w.DeletingAt = *deletingAt
	}
	w.SetStatus()
	return r, err
}

// addKubernetesWorkers fills in the workers of clusters, oldest first.
func addKubernetesWorkers(ctx context.Context, q querier, clusters []domain.KubernetesCluster) error {
	ids := make([]string, len(clusters))
	byID := make(map[string]*domain.KubernetesCluster, len(clusters))
	for i := range clusters {
		clusters[i].Workers = []domain.KubernetesWorker{}
		ids[i], byID[clusters[i].ID] = clusters[i].ID, &clusters[i]
	}
	rows, err := queryAll(ctx, q, scanKubernetesWorker, `
SELECT cluster_id, id, version, joined, ready, replacing, deleting_at, created_at
FROM kubernetes_workers WHERE cluster_id = ANY($1) ORDER BY created_at, id`, ids)
	if err != nil {
		return err
	}
	for _, r := range rows {
		byID[r.clusterID].Workers = append(byID[r.clusterID].Workers, r.worker)
	}
	return nil
}

// ChangeKubernetesWorkers marks workers as leaving and records new ones, whose VMs come after, and returns the cluster as
// it is then. What to change was worked out from read. When users have asked for another version or number of workers,
// or to replace one or not to, since, it no longer holds, and nothing changes. A worker that leaves already goes on doing so.
func (p *Postgres) ChangeKubernetesWorkers(ctx context.Context, read domain.KubernetesCluster, add int, remove []string) (domain.KubernetesCluster, error) {
	return p.changeKubernetesCluster(ctx, read.ProjectID, read.ID, false, func(tx pgx.Tx, before domain.KubernetesCluster) error {
		if before.Version != read.Version || before.WorkerCount != read.WorkerCount || !slices.Equal(replaced(before), replaced(read)) {
			return ErrKubernetesChanged
		}
		if _, err := tx.Exec(ctx, `
UPDATE kubernetes_workers SET deleting_at = COALESCE(deleting_at, now()) WHERE cluster_id = $1 AND id = ANY($2)`, read.ID, remove); err != nil {
			return err
		}
		for range add {
			suffix, err := randomID()
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO kubernetes_workers (id, cluster_id, version) VALUES ($1, $2, $3)`,
				read.ID+"-"+suffix[:6], read.ID, read.Version); err != nil {
				return err
			}
		}
		return nil
	})
}

// replaced lists the workers that are to be replaced.
func replaced(k domain.KubernetesCluster) []string {
	var ids []string
	for _, w := range k.Workers {
		if w.Replacing && w.DeletingAt.IsZero() {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// SetKubernetesWorkerReplacing records that another worker is to take the place of one, or not to after all. It fails when
// the cluster has not the version and number of workers of read any more, and for a worker that has yet to join, which is
// replaced anyway when it does not, or that goes already. One that is ready stays until the other is, which takes room in
// the quota. One that is not may go over it: a project at its limit could not repair its cluster otherwise.
func (p *Postgres) SetKubernetesWorkerReplacing(ctx context.Context, read domain.KubernetesCluster, id string, replacing bool) (domain.KubernetesCluster, error) {
	limited := replacing && slices.ContainsFunc(read.Workers, func(w domain.KubernetesWorker) bool { return w.ID == id && w.Ready })
	return p.changeKubernetesCluster(ctx, read.ProjectID, read.ID, limited, func(tx pgx.Tx, before domain.KubernetesCluster) error {
		if before.Version != read.Version || before.WorkerCount != read.WorkerCount {
			return ErrKubernetesChanged
		}
		i := slices.IndexFunc(before.Workers, func(w domain.KubernetesWorker) bool { return w.ID == id })
		switch {
		case i < 0:
			return ErrKubernetesWorkerNotFound
		case !before.Workers[i].DeletingAt.IsZero():
			return ErrKubernetesWorkerLeaving
		case !before.Workers[i].Joined:
			return ErrKubernetesWorkerCreating
		}
		_, err := tx.Exec(ctx, `UPDATE kubernetes_workers SET replacing = $2 WHERE id = $1`, id, replacing)
		return err
	})
}

// SetKubernetesWorkerNode records what was seen of a worker's node. A worker that has joined stays so.
func (p *Postgres) SetKubernetesWorkerNode(ctx context.Context, id string, joined, ready bool) error {
	_, err := p.pool.Exec(ctx, `
UPDATE kubernetes_workers SET joined = joined OR $2, ready = $3,
  not_ready_since = CASE WHEN $3 THEN NULL ELSE COALESCE(not_ready_since, now()) END
WHERE id = $1`, id, joined, ready)
	return err
}

// DeleteKubernetesWorker only removes the record, once the VM of a worker that was marked is gone.
func (p *Postgres) DeleteKubernetesWorker(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM kubernetes_workers WHERE id = $1`, id)
	return err
}
