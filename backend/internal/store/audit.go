package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// auditSchema refers to no user or project, so that the log outlives them.
const auditSchema = `
CREATE TABLE IF NOT EXISTS audit_logs (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at timestamptz NOT NULL DEFAULT now(),
  user_id text NOT NULL DEFAULT '',
  project_id text NOT NULL DEFAULT '',
  project_name text NOT NULL DEFAULT '', -- as it was then
  action text NOT NULL,
  target_id text NOT NULL DEFAULT '',
  status int NOT NULL DEFAULT 0,
  error_code text NOT NULL DEFAULT '',
  count int NOT NULL DEFAULT 1
);
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS detail text NOT NULL DEFAULT '';
ALTER TABLE audit_logs ADD COLUMN IF NOT EXISTS target_name text NOT NULL DEFAULT ''; -- as it was then
CREATE INDEX IF NOT EXISTS audit_logs_at ON audit_logs (at);
CREATE INDEX IF NOT EXISTS audit_logs_project ON audit_logs (project_id, id);
CREATE INDEX IF NOT EXISTS audit_logs_user ON audit_logs (user_id, id);
`

// auditProjectName is the name of the project in $2 now.
const auditProjectName = `COALESCE((SELECT name FROM projects WHERE id = $2), '')`

func (p *Postgres) StartAudit(ctx context.Context, e domain.AuditEntry) (int64, error) {
	var id int64
	err := p.pool.QueryRow(ctx, `INSERT INTO audit_logs (user_id, project_id, project_name, action, target_id) VALUES ($1, $2, `+auditProjectName+`, $3, $4) RETURNING id`,
		e.UserID, e.ProjectID, e.Action, e.TargetID).Scan(&id)
	return id, err
}

// FinishAudit writes how it ended: the target with its name, status, error code and detail.
func (p *Postgres) FinishAudit(ctx context.Context, id int64, end domain.AuditEntry) error {
	_, err := p.pool.Exec(ctx, `UPDATE audit_logs SET target_id = $2, status = $3, error_code = $4, detail = $5, target_name = $6 WHERE id = $1`,
		id, end.TargetID, end.Status, end.ErrorCode, end.Detail, end.TargetName)
	return err
}

// AuditNames says how to read the name of what a parameter of a route is the ID of, in the project in $2.
var AuditNames = map[string]string{
	"backupID":       auditNameIn("backups"),
	"clusterID":      auditNameIn("kubernetes_clusters"),
	"containerID":    auditNameIn("containers"),
	"floatingIPID":   `SELECT host(address) FROM floating_ips WHERE id = $1 AND project_id = $2`,
	"groupID":        auditNameIn("security_groups"),
	"imageID":        `SELECT name FROM images WHERE id = $1 AND COALESCE(project_id, '') = $2`, // a public one has no project
	"loadBalancerID": auditNameIn("load_balancers"),
	"machineTypeID":  `SELECT name FROM machine_types WHERE id = $1 AND $2 = ''`,
	"networkID":      auditNameIn("networks"),
	"snapshotID":     auditNameIn("snapshots"),
	"subnetID":       auditNameIn("subnets"),
	"vmID":           auditNameIn("virtual_machines"),
	"volumeID":       auditNameIn("volumes"),
}

func auditNameIn(table string) string {
	return `SELECT name FROM ` + table + ` WHERE id = $1 AND project_id = $2`
}

// AuditName is the name of what a route's parameter is the ID of. It is empty when the project has no such thing, or
// it has no name. Whoever asks must be allowed to use the project.
func (p *Postgres) AuditName(ctx context.Context, projectID, param, id string) (string, error) {
	query, ok := AuditNames[param]
	if !ok {
		return "", nil
	}
	var name string
	err := p.pool.QueryRow(ctx, query, id, projectID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// CountAudit writes an entry, or raises the count of the same one less than a minute old. Two at the same moment may
// become two lines.
func (p *Postgres) CountAudit(ctx context.Context, e domain.AuditEntry) error {
	_, err := p.pool.Exec(ctx, `
WITH same AS (
  UPDATE audit_logs SET count = count + 1 WHERE id = (
    SELECT id FROM audit_logs
    WHERE at > now() - interval '1 minute' AND user_id = $1 AND project_id = $2 AND action = $3 AND target_id = $4 AND status = $5 AND error_code = $6
    ORDER BY id DESC LIMIT 1)
  RETURNING id)
INSERT INTO audit_logs (user_id, project_id, project_name, action, target_id, status, error_code)
SELECT $1, $2, `+auditProjectName+`, $3, $4, $5, $6 WHERE NOT EXISTS (SELECT 1 FROM same)`,
		e.UserID, e.ProjectID, e.Action, e.TargetID, e.Status, e.ErrorCode)
	return err
}

// auditResult is domain.AuditEntry.Result. To somebody outside it a project is one that does not exist.
const auditResult = `CASE
  WHEN status = 0 THEN 'unknown'
  WHEN status < 400 THEN 'ok'
  WHEN status IN (401, 403, 429) OR error_code = 'PROJECT_NOT_FOUND' THEN 'refused'
  WHEN status = 499 THEN 'cancelled'
  ELSE 'failed' END`

func (p *Postgres) ListAudit(ctx context.Context, f domain.AuditFilter) ([]domain.AuditEntry, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.AuditEntry, error) {
		var e domain.AuditEntry
		err := row.Scan(&e.ID, &e.At, &e.UserID, &e.ProjectID, &e.ProjectName, &e.Action, &e.TargetID, &e.TargetName, &e.Status, &e.ErrorCode, &e.Count, &e.Detail, &e.Result)
		return e, err
	}, `
SELECT id, at, user_id, project_id, project_name, action, target_id, target_name, status, error_code, count, detail, `+auditResult+`
FROM audit_logs
WHERE ($1 = 0 OR id < $1) AND at >= $2 AND ($3 = '' OR project_id = $3) AND ($4 = '' OR `+auditResult+` = $4)
  AND ($5 = '' OR strpos(lower(user_id || ' ' || target_id || ' ' || target_name), lower($5)) > 0)
ORDER BY id DESC LIMIT $6`, f.Before, f.Since, f.ProjectID, f.Result, f.Search, f.Limit)
}

func (p *Postgres) DeleteOldAudit(ctx context.Context, before time.Time) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM audit_logs WHERE at < $1`, before)
	return err
}
