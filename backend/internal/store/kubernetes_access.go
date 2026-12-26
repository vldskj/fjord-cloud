package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const kubernetesAccessSchema = `
-- The account that a member has in a cluster. The row goes once the account has, so one of somebody who may no longer
-- use the project is one that still has to go.
CREATE TABLE IF NOT EXISTS kubernetes_access (
  cluster_id text NOT NULL REFERENCES kubernetes_clusters(id) ON DELETE CASCADE,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  -- The account's UID in the cluster; empty while it is being made or has to go.
  account_uid text NOT NULL DEFAULT '',
  -- When the kubeconfig that was made last ends; null before the first.
  expires_at timestamptz,
  PRIMARY KEY (cluster_id, user_id)
);
`

// ListKubernetesAccess returns who has an account in a cluster, and whether they still may.
func (p *Postgres) ListKubernetesAccess(ctx context.Context, clusterID string) ([]domain.KubernetesAccess, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.KubernetesAccess, error) {
		var a domain.KubernetesAccess
		var expires *time.Time
		err := row.Scan(&a.UserID, &a.DisplayName, &a.AccountUID, &expires, &a.Allowed)
		if expires != nil {
			a.ExpiresAt = *expires
		}
		return a, err
	}, `
SELECT a.user_id, u.display_name, a.account_uid, a.expires_at,
  NOT u.disabled AND u.deleted_at IS NULL AND (u.role = 'admin'
    OR EXISTS (SELECT 1 FROM project_members m WHERE m.project_id = k.project_id AND m.user_id = a.user_id))
FROM kubernetes_access a JOIN kubernetes_clusters k ON k.id = a.cluster_id JOIN users u ON u.id = a.user_id
WHERE a.cluster_id = $1 ORDER BY a.user_id`, clusterID)
}

// StartKubernetesAccess records that a member is given an account, before it is made, so that one whose making is cut
// short is found.
func (p *Postgres) StartKubernetesAccess(ctx context.Context, clusterID, userID string) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO kubernetes_access (cluster_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, clusterID, userID)
	return err
}

// SetKubernetesAccess returns ErrNotFound when the account is not the one of read any more: all were to go meanwhile.
func (p *Postgres) SetKubernetesAccess(ctx context.Context, clusterID, userID, read, accountUID string, expires time.Time) error {
	tag, err := p.pool.Exec(ctx, `UPDATE kubernetes_access SET account_uid = $4, expires_at = $5 WHERE cluster_id = $1 AND user_id = $2 AND account_uid = $3`,
		clusterID, userID, read, accountUID, expires)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ResetKubernetesAccess makes every account in a cluster one that has to go.
func (p *Postgres) ResetKubernetesAccess(ctx context.Context, clusterID string) error {
	_, err := p.pool.Exec(ctx, `UPDATE kubernetes_access SET account_uid = '' WHERE cluster_id = $1`, clusterID)
	return err
}

func (p *Postgres) DeleteKubernetesAccess(ctx context.Context, clusterID, userID string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM kubernetes_access WHERE cluster_id = $1 AND user_id = $2`, clusterID, userID)
	return err
}
