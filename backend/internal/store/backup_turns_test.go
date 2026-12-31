package store

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// turns runs the line on a database: each piece of work it takes is started and ended at once.
type turns struct {
	t           *testing.T
	db          *Postgres
	ctx         context.Context
	sfx         string
	n           int
	failDeletes bool // a delete fails, and its next try is due at once, as when it fails after the others' wait
}

func newTurns(t *testing.T) *turns {
	db, ctx, sfx := backupTestDB(t)
	exec(t, db, `INSERT INTO projects (id, name, description) VALUES ('zeta', 'Zeta', '') ON CONFLICT DO NOTHING`)
	t.Cleanup(func() {
		exec(t, db, `DELETE FROM backups WHERE project_id = 'zeta'`)
		exec(t, db, `DELETE FROM volumes WHERE project_id = 'zeta'`)
		exec(t, db, `DELETE FROM projects WHERE id = 'zeta'`)
	})
	return &turns{t: t, db: db, ctx: ctx, sfx: sfx}
}

func (s *turns) name(what string) string {
	s.n++
	return fmt.Sprintf("%s%d-%s", what, s.n, s.sfx)
}

// ready is a backup of project that is ready.
func (s *turns) ready(project string) domain.Backup {
	s.t.Helper()
	b := mustBackup(s.t, s.db, project, s.name("b"), createTestVolume(s.t, s.db, s.ctx, project, s.name("src")))
	if err := s.db.StartBackupWork(s.ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		s.t.Fatal(err)
	}
	if err := s.db.FinishBackup(s.ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}}, ""); err != nil {
		s.t.Fatal(err)
	}
	return b
}

func (s *turns) deleting(project string, n int) {
	s.t.Helper()
	for range n {
		if err := s.db.MarkBackupDeleting(s.ctx, project, s.ready(project).ID); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *turns) restoring(project string, n int) {
	s.t.Helper()
	b := s.ready(project)
	for range n {
		if _, err := s.db.CreateVolumeFromBackup(s.ctx, project, s.name("r"), b); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *turns) waiting(project string, n int) {
	s.t.Helper()
	for range n {
		mustBackup(s.t, s.db, project, s.name("w"), createTestVolume(s.t, s.db, s.ctx, project, s.name("ws")))
	}
}

// last sets the project that went last, as when the line ran before.
func (s *turns) last(project string) {
	exec(s.t, s.db, `UPDATE backup_store SET last_project = '`+project+`'`)
}

// take runs the next piece of work, and says what it was: its kind and its project, as "restore data".
func (s *turns) take() string {
	s.t.Helper()
	w, ok, err := s.db.NextBackupWork(s.ctx)
	if err != nil || !ok {
		s.t.Fatalf("next: %v %v", ok, err)
	}
	if err := s.db.StartBackupWork(s.ctx, w); err != nil {
		s.t.Fatal(err)
	}
	switch w.Kind {
	case BackupWorkRestore:
		err = s.db.FinishRestore(s.ctx, w.Volume.ID, "")
	case BackupWorkDelete:
		if s.failDeletes {
			err = s.db.FailBackupDelete(s.ctx, w.Backup.ID, "the store did not answer")
			exec(s.t, s.db, `UPDATE backups SET retry_at = now() - interval '1 second' WHERE id = '`+w.Backup.ID+`'`)
		} else {
			err = s.db.FinishBackupDelete(s.ctx, w.Backup.ID)
		}
	default:
		err = s.db.FinishBackup(s.ctx, w.Backup.ID, nil, "")
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return w.Kind + " " + w.Backup.ProjectID
}

func (s *turns) order(n int) []string {
	s.t.Helper()
	var got []string
	for range n {
		got = append(got, s.take())
	}
	return got
}

func (s *turns) count(n int) map[string]int {
	s.t.Helper()
	seen := map[string]int{}
	for range n {
		seen[s.take()]++
	}
	return seen
}

// Many backups of one project to delete do not hold back another project's restore whose turn it is: a delete and
// the restore take turns. When a backup's turn comes, the deletes not tried yet go one after the other first, as they
// make the room it may need.
func TestManyDeletesDoNotHoldBackARestore(t *testing.T) {
	s := newTurns(t)
	s.deleting("data", 6)
	s.waiting("platform", 1)
	s.restoring("zeta", 1)
	s.last("platform")
	want := "delete data,restore zeta,delete data,delete data,delete data,delete data,delete data,backup platform"
	if got := strings.Join(s.order(8), ","); got != want {
		t.Fatalf("order:\n got %s\nwant %s", got, want)
	}
}

// A backup asked for after four deletes is copied once the four are gone, not when the first is.
func TestABackupWaitsForTheDeletesBeforeIt(t *testing.T) {
	s := newTurns(t)
	s.deleting("platform", 4)
	s.waiting("platform", 1)
	want := "delete platform,delete platform,delete platform,delete platform,backup platform"
	if got := strings.Join(s.order(5), ","); got != want {
		t.Fatalf("order:\n got %s\nwant %s", got, want)
	}
}

// Deletes that failed before do not hold back a backup: they take turns with it.
func TestDeletesThatFailedLetABackupGo(t *testing.T) {
	s := newTurns(t)
	s.failDeletes = true
	s.deleting("platform", 2)
	exec(t, s.db, `UPDATE backups SET retry_at = now() - interval '1 second' WHERE status = 'Deleting'`)
	s.waiting("platform", 1)
	if got := strings.Join(s.order(2), ","); got != "delete platform,backup platform" {
		t.Fatalf("order: %s", got)
	}
}

// Deletes that fail and are tried again do not hold the line: the work whose turn it is gets every other turn.
func TestFailingDeletesDoNotHoldTheLine(t *testing.T) {
	s := newTurns(t)
	s.failDeletes = true
	s.deleting("data", 5)
	s.waiting("platform", 10)
	s.restoring("zeta", 10)
	// The first backup's turn, second, has the deletes not tried yet go first; then the deletes that failed take turns
	// with the rest.
	seen := s.count(20)
	if seen["delete data"] != 12 || seen["backup platform"] != 4 || seen["restore zeta"] != 4 {
		t.Fatalf("twenty turns: %v", seen)
	}
}

// A project whose volumes wait to be filled one after the other does not hold back another's delete.
func TestRestoresDoNotHoldBackADelete(t *testing.T) {
	s := newTurns(t)
	s.restoring("data", 8)
	s.deleting("platform", 1)
	s.last("")
	if got := s.take(); got != "delete platform" {
		t.Fatalf("first: %s", got)
	}
}

// All of these at once: deletes that keep failing, and two projects with restores and backups waiting.
func TestTurnsWithEverythingWaiting(t *testing.T) {
	s := newTurns(t)
	s.failDeletes = true
	s.deleting("zeta", 3)
	s.restoring("data", 6)
	s.waiting("data", 3)
	s.restoring("platform", 3)
	s.waiting("platform", 6)
	seen := s.count(24)
	if seen["delete zeta"] != 12 {
		t.Fatalf("deletes: %v", seen)
	}
	if data, platform := seen["restore data"]+seen["backup data"], seen["restore platform"]+seen["backup platform"]; data != 6 || platform != 6 {
		t.Fatalf("the projects: %v", seen)
	}
	if seen["restore data"] < 3 || seen["restore platform"] != 3 {
		t.Fatalf("restores go first in their project: %v", seen)
	}
}

// A delete that failed and is due again does not go before one not tried yet, which holds back the copies: else a
// delete that keeps failing would hold them back for good.
func TestADeleteNotTriedGoesBeforeOneThatFailed(t *testing.T) {
	s := newTurns(t)
	s.deleting("platform", 1)
	exec(t, s.db, `UPDATE backups SET retry_at = now() - interval '1 second' WHERE status = 'Deleting'`)
	s.deleting("platform", 1)
	s.waiting("platform", 1)
	var untried string
	if err := s.db.pool.QueryRow(s.ctx, `SELECT id FROM backups WHERE status = 'Deleting' AND retry_at IS NULL`).Scan(&untried); err != nil {
		t.Fatal(err)
	}
	if w, _, err := s.db.NextBackupWork(s.ctx); err != nil || w.Kind != BackupWorkDelete || w.Backup.ID != untried {
		t.Fatalf("first: %s %s %v, want delete %s", w.Kind, w.Backup.ID, err, untried)
	}
	if got := strings.Join(s.order(3), ","); got != "delete platform,backup platform,delete platform" {
		t.Fatalf("order: %s", got)
	}
}

// Deletes waiting, and a project that keeps asking for restores, do not hold another project's backup for as many
// restores as there are deletes: when its turn comes, the deletes go one after the other, then the backup.
func TestABackupsTurnHasTheDeletesGoFirst(t *testing.T) {
	s := newTurns(t)
	s.deleting("data", 12)
	s.restoring("data", 12)
	s.waiting("platform", 1)
	s.last("")
	want := "delete data,restore data" + strings.Repeat(",delete data", 11) + ",backup platform"
	if got := strings.Join(s.order(14), ","); got != want {
		t.Fatalf("order:\n got %s\nwant %s", got, want)
	}
}

// Deletes asked while the deletes before a backup go one after the other are done before it too, and still that ends:
// only backups there are can be deleted, and none is made meanwhile.
func TestDeletesAskedMeanwhileEnd(t *testing.T) {
	s := newTurns(t)
	more := make([]string, 5)
	for i := range more {
		more[i] = s.ready("platform").ID
	}
	s.deleting("platform", 2)
	s.waiting("platform", 1)
	var got []string
	for range 8 {
		if len(more) > 0 {
			if err := s.db.MarkBackupDeleting(s.ctx, "platform", more[0]); err != nil {
				t.Fatal(err)
			}
			more = more[1:]
		}
		got = append(got, s.take())
	}
	want := strings.TrimPrefix(strings.Repeat(",delete platform", 7), ",") + ",backup platform"
	if strings.Join(got, ",") != want {
		t.Fatalf("order:\n got %s\nwant %s", strings.Join(got, ","), want)
	}
}

// What a backup's turn costs a restore whose turn comes after it: it waits for the deletes not tried yet, which are
// as many as the backups there are to delete.
func TestARestoreAfterABackupsTurnWaitsForItsDeletes(t *testing.T) {
	s := newTurns(t)
	s.deleting("data", 6)
	s.waiting("platform", 1)
	s.restoring("zeta", 1)
	s.last("data")
	want := strings.TrimPrefix(strings.Repeat(",delete data", 6), ",") + ",backup platform,restore zeta"
	if got := strings.Join(s.order(8), ","); got != want {
		t.Fatalf("order:\n got %s\nwant %s", got, want)
	}
}
