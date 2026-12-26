package store

import (
	"context"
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
  not_ready_since timestamptz,
  deleting_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS kubernetes_workers_cluster ON kubernetes_workers (cluster_id);
`

type kubernetesWorkerRow struct {
	clusterID string
	worker    domain.KubernetesWorker
}

func scanKubernetesWorker(row pgx.CollectableRow) (kubernetesWorkerRow, error) {
	var r kubernetesWorkerRow
	w := &r.worker
	var notReadySince, deletingAt *time.Time
	err := row.Scan(&r.clusterID, &w.ID, &w.Version, &w.Joined, &w.Ready, &notReadySince, &deletingAt, &w.CreatedAt)
	if notReadySince != nil {
		w.NotReadySince = *notReadySince
	}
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
SELECT cluster_id, id, version, joined, ready, not_ready_since, deleting_at, created_at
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
// it is then. What to change was worked out from read. When users have asked for another version or number of workers
// since, it no longer holds, and nothing changes. A worker that leaves already goes on doing so.
func (p *Postgres) ChangeKubernetesWorkers(ctx context.Context, read domain.KubernetesCluster, add int, remove []string) (domain.KubernetesCluster, error) {
	return p.changeKubernetesCluster(ctx, read.ProjectID, read.ID, false, func(tx pgx.Tx, before domain.KubernetesCluster) error {
		if before.Version != read.Version || before.WorkerCount != read.WorkerCount {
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
