package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// backupSchema keeps backups apart from snapshots: they live in another store, outlive the project's disks, and are
// copied one at a time by a line whose one slot is in backup_store.
const backupSchema = `
CREATE TABLE IF NOT EXISTS backups (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  kind text NOT NULL DEFAULT 'volume',
  source_id text NOT NULL,
  source_name text NOT NULL,
  source_disk_generation integer NOT NULL DEFAULT 0,
  size_bytes bigint NOT NULL CHECK (size_bytes > 0),
  stored_bytes bigint NOT NULL DEFAULT 0,
  disks jsonb NOT NULL DEFAULT '[]',
  status text NOT NULL DEFAULT 'Queued',
  status_message text NOT NULL DEFAULT '',
  progress_bytes bigint NOT NULL DEFAULT 0,
  progress_at timestamptz,
  store_state text NOT NULL DEFAULT '',
  store_checked_at timestamptz,
  created_by text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  started_at timestamptz,
  finished_at timestamptz,
  UNIQUE (project_id, name)
);
CREATE INDEX IF NOT EXISTS backups_source_id ON backups (source_id);
CREATE INDEX IF NOT EXISTS backups_waiting ON backups (status, project_id, created_at) WHERE status IN ('Queued', 'Deleting');

-- A volume made from a backup is filled by the line; restore_state is where that is, empty once it is done.
ALTER TABLE volumes
  ADD COLUMN IF NOT EXISTS source_backup_id text,
  ADD COLUMN IF NOT EXISTS restore_state text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS restore_error text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS volumes_restoring ON volumes (restore_state, project_id, created_at) WHERE restore_state <> '';

-- What is known of the backup store, in one row. work_kind and work_id are the one thing the line does; they are
-- cleared only once its pod is gone.
CREATE TABLE IF NOT EXISTS backup_store (
  one boolean PRIMARY KEY DEFAULT true CHECK (one),
  store_id text NOT NULL DEFAULT '',
  last_project text NOT NULL DEFAULT '',
  work_kind text NOT NULL DEFAULT '',
  work_id text NOT NULL DEFAULT '',
  checked_at timestamptz,
  check_error text NOT NULL DEFAULT '',
  free_bytes bigint NOT NULL DEFAULT 0,
  total_bytes bigint NOT NULL DEFAULT 0
);
INSERT INTO backup_store (one) VALUES (true) ON CONFLICT DO NOTHING;

-- What the line knows of its work: whether its Job was started, how far it got and when it last got further, and how
-- it ended, kept before the Job and its log go. A delete that failed waits until retry_at.
ALTER TABLE backup_store
  ADD COLUMN IF NOT EXISTS work_started boolean NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS work_progress bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS work_progress_at timestamptz,
  ADD COLUMN IF NOT EXISTS work_outcome_at timestamptz,
  ADD COLUMN IF NOT EXISTS work_failure text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS work_result text NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN IF NOT EXISTS retry_at timestamptz;

-- store_read_at is when a check last read this store, mark and all. A version before it kept only the last check, so a
-- last check that went well counts too (GetBackupStore).
ALTER TABLE backup_store ADD COLUMN IF NOT EXISTS store_read_at timestamptz;

-- Whether the line's last work was a delete: a delete and other work take turns.
ALTER TABLE backup_store ADD COLUMN IF NOT EXISTS last_was_delete boolean NOT NULL DEFAULT false;
`

var (
	// ErrBackupNameInvalid is returned for a name that is not a lowercase DNS label.
	ErrBackupNameInvalid = errors.New("backup name must be lowercase letters, digits and hyphens, starting and ending with a letter or digit")
	// ErrBackupNameTaken is returned when the project already has a backup with that name.
	ErrBackupNameTaken = errors.New("a backup with this name already exists in the project")
	// ErrBackupNotFound is returned when the backup does not exist in the project.
	ErrBackupNotFound = errors.New("backup not found")
	// ErrBackupNotReady is returned when a volume is to be made from a backup that is not ready.
	ErrBackupNotReady = errors.New("the backup is not ready")
	// ErrBackupInProgress is returned for what has to wait until a backup of the volume is copied, or is cancelled.
	ErrBackupInProgress = errors.New("a backup of this volume is being made")
	// ErrBackupInUse is returned when a backup is to go while volumes are still being made from it.
	ErrBackupInUse = errors.New("volumes are being made from this backup")
	// ErrBackupLineBusy is returned when the line is asked to start something while it does something else.
	ErrBackupLineBusy = errors.New("the backup line is doing something else")
	// ErrBackupWorkGone is returned when what the line was to start was cancelled or deleted in the meantime.
	ErrBackupWorkGone = errors.New("the work was cancelled or deleted")
	// ErrBackupBeingCopied refuses to forget a backup that waits to be copied, is copied or is cancelled.
	ErrBackupBeingCopied = errors.New("the backup is waiting to be copied or being copied; delete it to cancel that first")
	// ErrVolumeRestoring is returned for a volume that is still being filled from its backup.
	ErrVolumeRestoring = errors.New("the volume is still being made from its backup")
	// ErrRestoreNotRunning is returned when cancelling the filling of a volume that is not waiting or being filled.
	ErrRestoreNotRunning = errors.New("the volume is not being made from its backup")
)

// The kinds of work of the line.
const (
	BackupWorkRestore = "restore"
	// BackupWorkRestoreVM fills the disks of a VM made from a backup.
	BackupWorkRestoreVM = "restorevm"
	BackupWorkDelete    = "delete"
	BackupWorkBackup    = "backup"
	BackupWorkCheck     = "check"
)

// The IDs of a check's work: whether it may write the store's mark.
const (
	BackupCheckMark = "mark"
	BackupCheckRead = "read"
)

const backupSelectColumns = `id, project_id, name, kind, source_id, source_name, source_disk_generation, size_bytes, stored_bytes, disks,
  status, status_message, progress_bytes, progress_at, store_state, store_checked_at, created_by, created_at, started_at, finished_at,
  parts, vm_settings`

func scanBackup(row pgx.Row) (domain.Backup, error) {
	var b domain.Backup
	var disks, parts, settings []byte
	err := row.Scan(&b.ID, &b.ProjectID, &b.Name, &b.Kind, &b.SourceID, &b.SourceName, &b.SourceDiskGeneration, &b.SizeBytes,
		&b.StoredBytes, &disks, &b.Status, &b.StatusMessage, &b.ProgressBytes, &b.ProgressAt, &b.StoreState, &b.StoreCheckedAt,
		&b.CreatedBy, &b.CreatedAt, &b.StartedAt, &b.FinishedAt, &parts, &settings)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Backup{}, ErrBackupNotFound
	}
	if err != nil {
		return domain.Backup{}, err
	}
	b.StatusReason = BackupReason(b.StatusMessage)
	if err := json.Unmarshal(disks, &b.Disks); err != nil {
		return domain.Backup{}, err
	}
	if err := json.Unmarshal(parts, &b.Parts); err != nil {
		return domain.Backup{}, err
	}
	if len(b.Parts) == 0 {
		b.Parts = nil
	}
	if settings != nil {
		b.VM = &domain.BackupVM{}
		if err := json.Unmarshal(settings, b.VM); err != nil {
			return domain.Backup{}, err
		}
	}
	return b, nil
}

// CreateBackup records a backup of a volume, to be copied when its turn comes.
func (p *Postgres) CreateBackup(ctx context.Context, projectID string, name string, v domain.Volume, createdBy string) (domain.Backup, error) {
	name = strings.TrimSpace(name)
	if !volumeName.MatchString(name) {
		return domain.Backup{}, ErrBackupNameInvalid
	}
	b, err := inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Backup, error) {
		// The volume as it is now, locked, so that an attach, a delete or a revert either went first or waits.
		v, err := scanVolume(tx.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, v.ID))
		if err != nil {
			return domain.Backup{}, err
		}
		if v.VMID != "" {
			return domain.Backup{}, ErrVolumeAttached
		}
		if v.RevertingTo != "" {
			return domain.Backup{}, ErrVolumeReverting
		}
		if v.RestoreState != "" {
			return domain.Backup{}, ErrVolumeRestoring
		}
		if err := volumeBackedUp(ctx, tx, v); err != nil {
			return domain.Backup{}, err
		}
		return scanBackup(tx.QueryRow(ctx, `
INSERT INTO backups (id, project_id, name, source_id, source_name, source_disk_generation, size_bytes, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING `+backupSelectColumns, newVolumeID(projectID, name), projectID, name, v.ID, v.Name, v.DiskGeneration, v.SizeBytes, createdBy))
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Backup{}, ErrBackupNameTaken
	}
	return b, err
}

func (p *Postgres) GetBackup(ctx context.Context, projectID string, id string) (domain.Backup, error) {
	return scanBackup(p.pool.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE project_id = $1 AND id = $2`, projectID, id))
}

// ListBackups returns a project's backups, newest first.
func (p *Postgres) ListBackups(ctx context.Context, projectID string) ([]domain.Backup, error) {
	return p.listBackups(ctx, `WHERE project_id = $1 ORDER BY created_at DESC, id`, projectID)
}

// ListBackupsOfVolume returns the backups taken of a volume, newest first.
func (p *Postgres) ListBackupsOfVolume(ctx context.Context, projectID string, volumeID string) ([]domain.Backup, error) {
	return p.listBackups(ctx, `WHERE project_id = $1 AND source_id = $2 ORDER BY created_at DESC, id`, projectID, volumeID)
}

// UnfinishedRestores returns the sizes of the backups that volumes still wait to be filled from, or are being
// filled from now.
func (p *Postgres) UnfinishedRestores(ctx context.Context) ([]int64, error) {
	rows, err := p.pool.Query(ctx, `SELECT size_bytes FROM (
  SELECT b.size_bytes, v.created_at, v.id FROM volumes v JOIN backups b ON b.id = v.source_backup_id
    WHERE v.restore_state IN ('Queued', 'Running') AND v.vm_id IS NULL
  UNION ALL
  SELECT b.size_bytes, m.created_at, m.id FROM virtual_machines m JOIN backups b ON b.id = m.source_backup_id
    WHERE m.restore_state IN ('Queued', 'Running')) r ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// ListAllBackups returns every project's backups, for the check of the store.
func (p *Postgres) ListAllBackups(ctx context.Context) ([]domain.Backup, error) {
	return p.listBackups(ctx, `ORDER BY project_id, created_at, id`)
}

func (p *Postgres) listBackups(ctx context.Context, where string, args ...any) ([]domain.Backup, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+backupSelectColumns+` FROM backups `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	backups := []domain.Backup{}
	for rows.Next() {
		b, err := scanBackup(rows)
		if err != nil {
			return nil, err
		}
		backups = append(backups, b)
	}
	return backups, rows.Err()
}

// nextInTurn picks, among rows, the oldest of the first project after the one that went last, going round to the
// first project when none is after it.
const nextInTurn = ` ORDER BY (project_id <= (SELECT last_project FROM backup_store)), project_id, created_at, id LIMIT 1`

// waitingInTurn is what waits to be filled or copied, for the first project after the one that went last: its
// volumes waiting to be made from a backup first, as somebody waits for them, then its VMs, then its backups to
// copy. Projects take turns across all of these.
const waitingInTurn = `SELECT kind, id FROM (
  SELECT 0 AS rank, '` + BackupWorkRestore + `' AS kind, id, project_id, created_at FROM volumes
    WHERE restore_state = 'Queued' AND vm_id IS NULL AND id <> ALL($1)
  UNION ALL
  SELECT 1, '` + BackupWorkRestoreVM + `', id, project_id, created_at FROM virtual_machines WHERE restore_state = 'Queued' AND id <> ALL($1)
  UNION ALL
  SELECT 2, '` + BackupWorkBackup + `', id, project_id, created_at FROM backups
    WHERE status = 'Queued' AND (retry_at IS NULL OR retry_at <= now())
) w ORDER BY (project_id <= (SELECT last_project FROM backup_store)), project_id, rank, created_at, id LIMIT 1`

// NextBackupWork returns what the line is to do next, and false when it is doing something, or there is nothing to do.
// A backup whose files are to go, as it frees space, and the work whose turn it is (waitingInTurn) take turns: one
// delete, then one of the rest, and deletes one after the other only when nothing else waits. When it is a backup's
// turn, the deletes not tried yet go one after the other first, as they free the room a copy may need; one that failed
// does not, as it may fail again. A delete does not take a project's turn.
// Restores of the volumes and VMs in skip are passed over: their disks are not ready.
func (p *Postgres) NextBackupWork(ctx context.Context, skip ...string) (domain.BackupWork, bool, error) {
	var kind string
	var lastWasDelete bool
	if err := p.pool.QueryRow(ctx, `SELECT work_kind, last_was_delete FROM backup_store`).Scan(&kind, &lastWasDelete); err != nil {
		return domain.BackupWork{}, false, err
	}
	if kind != "" {
		return domain.BackupWork{}, false, nil
	}
	if skip == nil {
		skip = []string{}
	}
	var next, id string
	if err := p.pool.QueryRow(ctx, waitingInTurn, skip).Scan(&next, &id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.BackupWork{}, false, err
	}
	untried := false
	if next == BackupWorkBackup {
		if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM backups WHERE status = $1 AND retry_at IS NULL)`,
			domain.BackupDeleting).Scan(&untried); err != nil {
			return domain.BackupWork{}, false, err
		}
	}
	if next == "" || !lastWasDelete || untried {
		// One not tried yet goes before one that failed: a backup waits for those.
		b, err := scanBackup(p.pool.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups
WHERE status = $1 AND (retry_at IS NULL OR retry_at <= now())
ORDER BY retry_at IS NOT NULL, (project_id <= (SELECT last_project FROM backup_store)), project_id, created_at, id LIMIT 1`,
			domain.BackupDeleting))
		if err == nil {
			return domain.BackupWork{Kind: BackupWorkDelete, Backup: b}, true, nil
		}
		if !errors.Is(err, ErrBackupNotFound) || next == "" {
			return domain.BackupWork{}, false, ignoreNotFound(err, ErrBackupNotFound)
		}
	}
	switch next {
	case BackupWorkRestore:
		// A volume a VM's restore fills is attached to that VM, and is filled with it.
		v, err := scanVolume(p.pool.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE id = $1`, id))
		if err != nil {
			return domain.BackupWork{}, false, err
		}
		age, err := ageOf(ctx, p.pool, "volumes", v.ID)
		if err != nil {
			return domain.BackupWork{}, false, err
		}
		b, err := p.GetBackup(ctx, v.ProjectID, v.SourceBackupID)
		return domain.BackupWork{Kind: BackupWorkRestore, Backup: b, Volume: v, Age: age}, err == nil, err
	case BackupWorkRestoreVM:
		vm, volumes, b, err := p.vmRestoreWork(ctx, p.pool, id)
		if err != nil {
			return domain.BackupWork{}, false, err
		}
		age, err := ageOf(ctx, p.pool, "virtual_machines", id)
		return domain.BackupWork{Kind: BackupWorkRestoreVM, Backup: b, VM: vm, Volumes: volumes, Age: age}, err == nil, err
	}
	b, err := scanBackup(p.pool.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE id = $1`, id))
	return domain.BackupWork{Kind: BackupWorkBackup, Backup: b}, err == nil, err
}

// ignoreNotFound is err, or nil when it is notFound.
func ignoreNotFound(err, notFound error) error {
	if errors.Is(err, notFound) {
		return nil
	}
	return err
}

// workID is what work_id holds for a piece of work: the volume of a restore, the backup otherwise.
func workID(w domain.BackupWork) string {
	switch w.Kind {
	case BackupWorkRestore:
		return w.Volume.ID
	case BackupWorkRestoreVM:
		return w.VM.ID
	}
	return w.Backup.ID
}

// StartBackupWork takes the line's one slot for w, and marks what it works on as running. It fails with
// ErrBackupLineBusy when the slot is taken, and with ErrBackupWorkGone when w was cancelled or deleted meanwhile.
func (p *Postgres) StartBackupWork(ctx context.Context, w domain.BackupWork) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var kind string
		if err := tx.QueryRow(ctx, `SELECT work_kind FROM backup_store FOR UPDATE`).Scan(&kind); err != nil {
			return err
		}
		if kind != "" {
			return ErrBackupLineBusy
		}
		var tag pgconn.CommandTag
		var err error
		switch w.Kind {
		case BackupWorkRestore:
			tag, err = tx.Exec(ctx, `UPDATE volumes SET restore_state = 'Running' WHERE id = $1 AND restore_state = 'Queued'`, w.Volume.ID)
		case BackupWorkRestoreVM:
			var moved bool
			if moved, err = setVMRestore(ctx, tx, w.VM.ID, `restore_state = 'Running'`, []string{domain.RestoreQueued}); err != nil {
				return err
			}
			if !moved {
				return ErrBackupWorkGone
			}
			return takeLine(ctx, tx, w.Kind, workID(w), w.Backup.ProjectID)
		case BackupWorkDelete:
			tag, err = tx.Exec(ctx, `UPDATE backups SET status_message = '' WHERE id = $1 AND status = 'Deleting'`, w.Backup.ID)
		case BackupWorkBackup:
			tag, err = tx.Exec(ctx, `
UPDATE backups SET status = 'Running', started_at = now(), progress_bytes = 0, progress_at = now()
WHERE id = $1 AND status = 'Queued'`, w.Backup.ID)
		default:
			return errors.New("unknown backup work " + w.Kind)
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrBackupWorkGone
		}
		project := w.Backup.ProjectID
		if w.Kind == BackupWorkDelete {
			project = "" // it takes no project's turn
		}
		return takeLine(ctx, tx, w.Kind, workID(w), project)
	})
}

// takeLine gives the slot to a piece of work, with nothing known of it yet.
func takeLine(ctx context.Context, tx pgx.Tx, kind, id, project string) error {
	_, err := tx.Exec(ctx, `
UPDATE backup_store SET work_kind = $1, work_id = $2, last_project = CASE WHEN $3 = '' THEN last_project ELSE $3 END,
  last_was_delete = CASE WHEN $1 = '`+BackupWorkCheck+`' THEN last_was_delete ELSE $1 = '`+BackupWorkDelete+`' END,
  work_started = false, work_progress = 0, work_progress_at = now(), work_outcome_at = NULL, work_failure = '', work_result = ''`,
		kind, id, project)
	return err
}

// StartCheckWork takes the slot for a check of the store; with mark the check may write the store's mark.
func (p *Postgres) StartCheckWork(ctx context.Context, mark bool) error {
	id := BackupCheckRead
	if mark {
		id = BackupCheckMark
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var kind string
		if err := tx.QueryRow(ctx, `SELECT work_kind FROM backup_store FOR UPDATE`).Scan(&kind); err != nil {
			return err
		}
		if kind != "" {
			return ErrBackupLineBusy
		}
		return takeLine(ctx, tx, BackupWorkCheck, id, "")
	})
}

// FinishCheck frees the slot of a check.
func (p *Postgres) FinishCheck(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, `UPDATE backup_store SET work_kind = '', work_id = '' WHERE work_kind = 'check'`)
	return err
}

// LineWork is what the line does and what it knows of it.
type LineWork struct {
	Busy     bool
	Kind, ID string
	// Started says whether its Job was made.
	Started bool
	// Progress is how much of the disk was done, and ProgressAge how long ago that last grew, by the database's clock.
	Progress    int64
	ProgressAge time.Duration
	// OutcomeSet says how it ended is known, OutcomeAge how long ago: Failure is empty when it went well, and Result
	// is what it found.
	OutcomeSet bool
	OutcomeAge time.Duration
	Failure    string
	Result     string
	// Backup is the backup it works on; Volume the volume a restore fills; VM and Volumes what a VM's restore fills.
	Backup  domain.Backup
	Volume  domain.Volume
	VM      domain.VirtualMachine
	Volumes []domain.Volume
}

// CurrentBackupWork returns what the line does, with the rows it works on.
func (p *Postgres) CurrentBackupWork(ctx context.Context) (LineWork, error) {
	var w LineWork
	var progressAge, outcomeAge *float64
	if err := p.pool.QueryRow(ctx, `
SELECT work_kind, work_id, work_started, work_progress, extract(epoch FROM now() - work_progress_at)::float8,
  extract(epoch FROM now() - work_outcome_at)::float8, work_failure, work_result FROM backup_store`).
		Scan(&w.Kind, &w.ID, &w.Started, &w.Progress, &progressAge, &outcomeAge, &w.Failure, &w.Result); err != nil {
		return w, err
	}
	w.Busy, w.OutcomeSet = w.Kind != "", outcomeAge != nil
	w.ProgressAge, w.OutcomeAge = seconds(progressAge), seconds(outcomeAge)
	var err error
	switch w.Kind {
	case BackupWorkBackup, BackupWorkDelete:
		w.Backup, err = scanBackup(p.pool.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE id = $1`, w.ID))
	case BackupWorkRestore:
		if w.Volume, err = scanVolume(p.pool.QueryRow(ctx, `SELECT `+volumeSelectColumns+` FROM volumes WHERE id = $1`, w.ID)); err == nil {
			w.Backup, err = p.GetBackup(ctx, w.Volume.ProjectID, w.Volume.SourceBackupID)
		}
	case BackupWorkRestoreVM:
		w.VM, w.Volumes, w.Backup, err = p.vmRestoreWork(ctx, p.pool, w.ID)
	}
	return w, err
}

// seconds is a duration from what the database counted, 0 for none.
func seconds(s *float64) time.Duration {
	if s == nil {
		return 0
	}
	return time.Duration(*s * float64(time.Second))
}

// MarkWorkStarted records that the Job of the work was made.
func (p *Postgres) MarkWorkStarted(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `UPDATE backup_store SET work_started = true WHERE work_id = $1`, id)
	return err
}

// RecordWorkProgress records how much of the disk the work has done; the time moves only when it grows. A backup's
// row gets it too, for the console.
func (p *Postgres) RecordWorkProgress(ctx context.Context, id string, bytes int64) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
UPDATE backup_store SET work_progress_at = CASE WHEN $2 > work_progress THEN now() ELSE work_progress_at END,
  work_progress = GREATEST(work_progress, $2)
WHERE work_id = $1`, id, bytes); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
UPDATE backups SET progress_at = CASE WHEN $2 > progress_bytes THEN now() ELSE progress_at END,
  progress_bytes = GREATEST(progress_bytes, $2)
WHERE id = $1 AND status IN ('Running', 'Cancelling')`, id, bytes)
		return err
	})
}

// SetWorkOutcome keeps how the work ended, the first time it is told.
func (p *Postgres) SetWorkOutcome(ctx context.Context, id string, failure string, result string) error {
	_, err := p.pool.Exec(ctx, `
UPDATE backup_store SET work_outcome_at = now(), work_failure = $2, work_result = $3
WHERE work_id = $1 AND work_outcome_at IS NULL`, id, failure, result)
	return err
}

// freeLine gives the slot back if id holds it.
func freeLine(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE backup_store SET work_kind = '', work_id = '' WHERE work_id = $1`, id)
	return err
}

// FinishBackup ends the copy of a backup whose pod is gone: ready with its disks when failure is empty, failed with it
// otherwise. A backup cancelled meanwhile goes on to have its files deleted.
func (p *Postgres) FinishBackup(ctx context.Context, id string, disks []domain.BackupDisk, failure string) error {
	if disks == nil {
		disks = []domain.BackupDisk{}
	}
	encoded, err := json.Marshal(disks)
	if err != nil {
		return err
	}
	var stored int64
	for _, d := range disks {
		stored += d.FileBytes
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
UPDATE backups SET
  status = CASE WHEN status = 'Cancelling' THEN 'Deleting' WHEN $2 = '' THEN 'Ready' ELSE 'Failed' END,
  status_message = CASE WHEN status = 'Cancelling' THEN '' ELSE $2 END,
  disks = CASE WHEN status <> 'Cancelling' AND $2 = '' THEN $3::jsonb ELSE disks END,
  stored_bytes = CASE WHEN status <> 'Cancelling' AND $2 = '' THEN $4 ELSE stored_bytes END,
  finished_at = now()
WHERE id = $1 AND status IN ('Running', 'Cancelling')`, id, failure, encoded, stored); err != nil {
			return err
		}
		return freeLine(ctx, tx, id)
	})
}

// FinishBackupDelete removes the row of a backup whose files are gone, and frees the line.
func (p *Postgres) FinishBackupDelete(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM backups WHERE id = $1 AND status = 'Deleting'`, id); err != nil {
			return err
		}
		return freeLine(ctx, tx, id)
	})
}

// deleteRetryAfter is how long a backup whose files could not be deleted waits for its next try.
const deleteRetryAfter = `interval '10 minutes'`

// FailBackupDelete keeps a backup whose files could not be deleted in Deleting, with why, and frees the line; it is
// tried again after a while.
func (p *Postgres) FailBackupDelete(ctx context.Context, id string, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE backups SET status_message = $2, retry_at = now() + `+deleteRetryAfter+`
WHERE id = $1 AND status = 'Deleting'`, id, why); err != nil {
			return err
		}
		return freeLine(ctx, tx, id)
	})
}

// ForgetBackup deletes the record of a ready or failed backup, or of one whose files wait to be deleted, and leaves
// its files as they are: for a store lost for good, where they cannot be deleted. Not while the backup is copied,
// nor while the line works on it, nor while a volume or VM is being made from it. It returns the backup forgotten.
func (p *Postgres) ForgetBackup(ctx context.Context, projectID string, id string) (domain.Backup, error) {
	var b domain.Backup
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var err error
		if b, err = scanBackup(tx.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id)); err != nil {
			return err
		}
		switch b.Status {
		case domain.BackupReady, domain.BackupFailed, domain.BackupDeleting:
		default:
			return ErrBackupBeingCopied
		}
		var working bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM backup_store WHERE work_id = $1)`, id).Scan(&working); err != nil {
			return err
		}
		if working {
			return fmt.Errorf("%w: its files are being deleted now; try again once that pod is gone", ErrBackupLineBusy)
		}
		var using []string
		rows, err := tx.Query(ctx, `SELECT 'volume ' || name FROM volumes WHERE source_backup_id = $1 AND restore_state <> ''
UNION ALL SELECT 'virtual machine ' || name FROM virtual_machines WHERE source_backup_id = $1 AND restore_state <> '' ORDER BY 1`, id)
		if err != nil {
			return err
		}
		if using, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if len(using) > 0 {
			return fmt.Errorf("%w: %s; delete it first", ErrBackupInUse, strings.Join(using, ", "))
		}
		_, err = tx.Exec(ctx, `DELETE FROM backups WHERE id = $1`, id)
		return err
	})
	return b, err
}

// MarkBackupDeleting asks for a backup to go. A backup still waiting goes at once, as it has no files; a ready or
// failed one waits for the line to delete its files. One being copied is cancelled instead.
func (p *Postgres) MarkBackupDeleting(ctx context.Context, projectID string, id string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		b, err := scanBackup(tx.QueryRow(ctx, `SELECT `+backupSelectColumns+` FROM backups WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id))
		if err != nil {
			return err
		}
		var restoring []string
		rows, err := tx.Query(ctx, `SELECT name FROM volumes WHERE source_backup_id = $1 AND restore_state <> '' ORDER BY name`, id)
		if err != nil {
			return err
		}
		if restoring, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if len(restoring) > 0 {
			return fmt.Errorf("%w: volume %s; delete it, or wait until it is made", ErrBackupInUse, strings.Join(restoring, ", "))
		}
		if rows, err = tx.Query(ctx, `SELECT name FROM virtual_machines WHERE source_backup_id = $1 AND restore_state <> '' ORDER BY name`, id); err != nil {
			return err
		}
		if restoring, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if len(restoring) > 0 {
			return fmt.Errorf("%w: virtual machine %s; delete it, or wait until it is made", ErrBackupInUse, strings.Join(restoring, ", "))
		}
		switch b.Status {
		case domain.BackupQueued:
			_, err = tx.Exec(ctx, `DELETE FROM backups WHERE id = $1`, id)
		case domain.BackupReady, domain.BackupFailed:
			_, err = tx.Exec(ctx, `UPDATE backups SET status = 'Deleting', status_message = '' WHERE id = $1`, id)
		case domain.BackupRunning:
			_, err = tx.Exec(ctx, `UPDATE backups SET status = 'Cancelling' WHERE id = $1`, id)
		}
		return err
	})
}

// CreateVolumeFromBackup records a volume to be made from a ready backup, the size of the backup's volume. The line
// fills it in its turn.
func (p *Postgres) CreateVolumeFromBackup(ctx context.Context, projectID string, name string, b domain.Backup) (domain.Volume, error) {
	name = strings.TrimSpace(name)
	if !volumeName.MatchString(name) {
		return domain.Volume{}, ErrVolumeNameInvalid
	}
	v, err := inQuota(ctx, p, projectID, func(tx pgx.Tx) (domain.Volume, error) {
		var status, kind string
		if err := tx.QueryRow(ctx, `SELECT status, kind FROM backups WHERE project_id = $1 AND id = $2 FOR SHARE`, projectID, b.ID).Scan(&status, &kind); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.Volume{}, ErrBackupNotFound
			}
			return domain.Volume{}, err
		}
		if kind != domain.BackupKindVolume {
			return domain.Volume{}, ErrBackupNotVolume
		}
		if status != domain.BackupReady {
			return domain.Volume{}, ErrBackupNotReady
		}
		return scanVolume(tx.QueryRow(ctx, `
INSERT INTO volumes (id, project_id, name, size_bytes, source_backup_id, restore_state)
VALUES ($1, $2, $3, $4, $5, 'Queued')
RETURNING `+volumeSelectColumns, newVolumeID(projectID, name), projectID, name, b.SizeBytes, b.ID))
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Volume{}, ErrVolumeNameTaken
	}
	return v, err
}

// ListVolumesFromBackup returns the volumes made from a backup, oldest first.
func (p *Postgres) ListVolumesFromBackup(ctx context.Context, projectID string, backupID string) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `WHERE project_id = $1 AND source_backup_id = $2 ORDER BY created_at, id`, projectID, backupID)
}

// RestoreCancelled is why a volume whose filling was cancelled failed; the line deletes it next.
const RestoreCancelled = "cancelled"

// FinishRestore ends the filling of a volume whose pod is gone: done when failure is empty, failed with it otherwise.
// A volume whose filling was cancelled fails with RestoreCancelled, so that it can be deleted.
func (p *Postgres) FinishRestore(ctx context.Context, volumeID string, failure string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
UPDATE volumes SET
  restore_state = CASE WHEN restore_state = 'Cancelling' OR $2 <> '' THEN 'Failed' ELSE '' END,
  restore_error = CASE WHEN restore_state = 'Cancelling' THEN '`+RestoreCancelled+`' ELSE $2 END
WHERE id = $1 AND restore_state IN ('Running', 'Cancelling')`, volumeID, failure); err != nil {
			return err
		}
		return freeLine(ctx, tx, volumeID)
	})
}

// HoldRestore ends the line's fill of a volume that may hold data it was not filled with: it is kept, held.
func (p *Postgres) HoldRestore(ctx context.Context, volumeID string, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE volumes SET restore_state = 'Held', restore_error = $2
WHERE id = $1 AND restore_state IN ('Running', 'Cancelling')`, volumeID, why); err != nil {
			return err
		}
		return freeLine(ctx, tx, volumeID)
	})
}

// HoldQueuedRestore holds a volume that waits to be filled and may hold data, as its disk is found in use.
func (p *Postgres) HoldQueuedRestore(ctx context.Context, volumeID string, why string) error {
	_, err := p.pool.Exec(ctx, `UPDATE volumes SET restore_state = 'Held', restore_error = $2 WHERE id = $1 AND restore_state = 'Queued'`, volumeID, why)
	return err
}

// AcceptRestore keeps a held volume as it is, for its owner who has looked at it: it is then a volume like any other.
func (p *Postgres) AcceptRestore(ctx context.Context, projectID string, volumeID string) (domain.Volume, error) {
	v, err := scanVolume(p.pool.QueryRow(ctx, `UPDATE volumes SET restore_state = '', restore_error = ''
WHERE project_id = $1 AND id = $2 AND restore_state = 'Held' AND vm_id IS NULL RETURNING `+volumeSelectColumns, projectID, volumeID))
	if errors.Is(err, ErrVolumeNotFound) {
		if _, gerr := p.GetVolume(ctx, projectID, volumeID); gerr == nil {
			return domain.Volume{}, ErrVolumeRestoring
		}
	}
	return v, err
}

// ListUnfinishedRestores returns the volumes still to be filled from a backup, being filled, or being cancelled.
func (p *Postgres) ListUnfinishedRestores(ctx context.Context) ([]domain.Volume, error) {
	return p.listVolumes(ctx, `WHERE restore_state IN ('Queued', 'Running', 'Cancelling') AND vm_id IS NULL ORDER BY created_at, id`)
}

// FailQueuedRestore fails a volume that waits to be filled and cannot be, without the line's slot.
func (p *Postgres) FailQueuedRestore(ctx context.Context, volumeID string, why string) error {
	_, err := p.pool.Exec(ctx, `UPDATE volumes SET restore_state = 'Failed', restore_error = $2 WHERE id = $1 AND restore_state = 'Queued'`, volumeID, why)
	return err
}

// CancelRestore asks for the filling of a volume to stop. A volume still waiting is left for the caller to delete
// at once; one being filled is marked Cancelling, and the line stops its pod.
func (p *Postgres) CancelRestore(ctx context.Context, projectID string, volumeID string) (domain.Volume, error) {
	v, err := scanVolume(p.pool.QueryRow(ctx, `
UPDATE volumes SET restore_state = CASE WHEN restore_state = 'Running' THEN 'Cancelling' ELSE restore_state END
WHERE project_id = $1 AND id = $2 AND restore_state IN ('Queued', 'Running', 'Cancelling') AND vm_id IS NULL
RETURNING `+volumeSelectColumns, projectID, volumeID))
	if errors.Is(err, ErrVolumeNotFound) {
		if _, gerr := p.GetVolume(ctx, projectID, volumeID); gerr == nil {
			return domain.Volume{}, ErrRestoreNotRunning
		}
	}
	return v, err
}

// GetBackupStore returns what is known of the backup store.
func (p *Postgres) GetBackupStore(ctx context.Context) (domain.BackupStoreState, error) {
	var s domain.BackupStoreState
	var age *float64
	var readAge *float64
	err := p.pool.QueryRow(ctx, `
SELECT store_id, last_project, checked_at, extract(epoch FROM now() - checked_at)::float8, check_error, free_bytes, total_bytes,
  read_at, extract(epoch FROM now() - read_at)::float8
FROM (SELECT *, GREATEST(store_read_at, CASE WHEN check_error = '' THEN checked_at END) AS read_at FROM backup_store) s`).
		Scan(&s.StoreID, &s.LastProject, &s.CheckedAt, &age, &s.CheckError, &s.FreeBytes, &s.TotalBytes, &s.ReadAt, &readAge)
	s.CheckAge, s.ReadAge = seconds(age), seconds(readAge)
	return s, err
}

// AdoptStoreID keeps the store's mark when none is kept yet, and returns the one kept; a store whose mark differs is
// another store.
func (p *Postgres) AdoptStoreID(ctx context.Context, id string) (string, error) {
	var kept string
	err := p.pool.QueryRow(ctx, `
UPDATE backup_store SET store_id = CASE WHEN store_id = '' THEN $1 ELSE store_id END RETURNING store_id`, id).Scan(&kept)
	return kept, err
}

// StoreNotThisOne is the error of a check that read a store whose mark is not the one this database keeps.
const StoreNotThisOne = "the backup store is not the one this database knows"

// StoreCheck is what a check of the store found: the mark, the space, and the backups whose files are there.
type StoreCheck struct {
	StoreID    string
	FreeBytes  int64
	TotalBytes int64
	// Present holds "<project>/<backup>" for each backup.json found.
	Present map[string]bool
}

// RecordStoreCheck records a check of the store. When the check failed (why is not empty) or the mark is not the
// one kept, nothing can be said of any backup, and every one is unknown; otherwise a ready backup is present or
// missing as found. Backups not yet ready are left as they are.
func (p *Postgres) RecordStoreCheck(ctx context.Context, c StoreCheck, why string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var kept string
		if err := tx.QueryRow(ctx, `SELECT store_id FROM backup_store FOR UPDATE`).Scan(&kept); err != nil {
			return err
		}
		if why == "" && (kept == "" || c.StoreID != kept) {
			why = StoreNotThisOne
		}
		if _, err := tx.Exec(ctx, `
UPDATE backup_store SET checked_at = now(), check_error = $1, store_read_at = CASE WHEN $1 = '' THEN now() ELSE store_read_at END,
  free_bytes = CASE WHEN $1 = '' THEN $2 ELSE free_bytes END, total_bytes = CASE WHEN $1 = '' THEN $3 ELSE total_bytes END`,
			why, c.FreeBytes, c.TotalBytes); err != nil {
			return err
		}
		if why != "" {
			_, err := tx.Exec(ctx, `UPDATE backups SET store_state = '', store_checked_at = now() WHERE status = 'Ready'`)
			return err
		}
		present := make([]string, 0, len(c.Present))
		for k := range c.Present {
			present = append(present, k)
		}
		_, err := tx.Exec(ctx, `
UPDATE backups SET store_checked_at = now(),
  store_state = CASE WHEN project_id || '/' || id = ANY($1) THEN 'present' ELSE 'missing' END
WHERE status = 'Ready'`, present)
		return err
	})
}

// volumeBackedUp says why the volume cannot change now: a backup of it not yet copied or cancelled, or a fill from its
// backup not done. A failed fill does not hold the volume: it can be deleted.
func volumeBackedUp(ctx context.Context, q queryer, v domain.Volume) error {
	if v.RestoreState != "" && v.RestoreState != domain.RestoreFailed && v.RestoreState != domain.RestoreHeld {
		return ErrVolumeRestoring
	}
	var held bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM backups WHERE kind = 'volume' AND source_id = $1 AND status IN ('Queued', 'Running', 'Cancelling'))`, v.ID).Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrBackupInProgress
	}
	// An attached volume is in its VM's backup.
	if v.VMID != "" {
		return vmBackedUp(ctx, q, v.VMID)
	}
	return nil
}

// CheckVolumeFree says whether a snapshot can be taken of a volume: not while a backup of it waits or is copied, nor
// while it is filled from a backup. It holds nothing. A grow checks the same in its own transaction (GrowVolume).
func (p *Postgres) CheckVolumeFree(ctx context.Context, projectID string, volumeID string) error {
	v, err := p.GetVolume(ctx, projectID, volumeID)
	if err != nil {
		return err
	}
	if err := volumeBackedUp(ctx, p.pool, v); err != nil {
		return err
	}
	if v.RestoreState == domain.RestoreFailed || v.RestoreState == domain.RestoreHeld {
		return ErrVolumeRestoring
	}
	return nil
}
