package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// backupTestDB is a database whose backups and volumes being made from backups are only the test's: the line of disk
// copies is the whole database's.
func backupTestDB(t *testing.T) (*Postgres, context.Context, string) {
	t.Helper()
	db, ctx, sfx := openVolumeTestDB(t)
	exec(t, db, `DELETE FROM backups`)
	exec(t, db, `UPDATE volumes SET restore_state = '' WHERE restore_state <> ''`)
	exec(t, db, `UPDATE virtual_machines SET restore_state = '' WHERE restore_state <> ''`)
	exec(t, db, `UPDATE backup_store SET work_kind = '', work_id = '', last_project = '', store_id = '', check_error = '', store_read_at = NULL,
  last_was_delete = false`)
	t.Cleanup(func() {
		exec(t, db, `DELETE FROM backups`)
		exec(t, db, `UPDATE volumes SET restore_state = '' WHERE restore_state <> ''`)
		exec(t, db, `UPDATE virtual_machines SET restore_state = '' WHERE restore_state <> ''`)
	})
	return db, ctx, sfx
}

func TestBackupNameRules(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "bsrc-"+sfx)
	for _, name := range []string{"", "Upper", "under_score", "-lead", "trail-"} {
		if _, err := db.CreateBackup(ctx, "platform", name, v, "admin"); !errors.Is(err, ErrBackupNameInvalid) {
			t.Fatalf("name %q: %v", name, err)
		}
	}
	b, err := db.CreateBackup(ctx, "platform", " bk-"+sfx+" ", v, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "bk-"+sfx || !strings.HasPrefix(b.ID, "platform-bk-"+sfx+"-") || b.Kind != domain.BackupKindVolume ||
		b.SourceID != v.ID || b.SourceName != v.Name || b.SizeBytes != v.SizeBytes || b.Status != domain.BackupQueued ||
		b.CreatedBy != "admin" {
		t.Fatalf("unexpected backup %+v", b)
	}
	v2 := createTestVolume(t, db, ctx, "platform", "bsrc2-"+sfx)
	if _, err := db.CreateBackup(ctx, "platform", "bk-"+sfx, v2, "admin"); !errors.Is(err, ErrBackupNameTaken) {
		t.Fatalf("same name: %v", err)
	}
	if _, err := db.GetBackup(ctx, "data", b.ID); !errors.Is(err, ErrBackupNotFound) {
		t.Fatalf("another project's backup: %v", err)
	}
}

// A backup outlives its volume, and keeps the volume's name and size.
func TestBackupOutlivesItsVolume(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "bgone-"+sfx)
	b, err := db.CreateBackup(ctx, "platform", "bkeep-"+sfx, v, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetBackup(ctx, "platform", b.ID)
	if err != nil || got.SourceName != "bgone-"+sfx || got.SizeBytes != 1<<30 {
		t.Fatalf("%+v %v", got, err)
	}
}

// Backups count in the project's quota by the size of what they were taken of.
func TestBackupQuota(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "data", "bq-"+sfx)
	if _, err := db.UpdateProject(ctx, "data", nil, nil, domain.ProjectAmounts{domain.QuotaBackups: 1 + countBackups(t, db, "data")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec(t, db, `UPDATE projects SET quota = '{}' WHERE id = 'data'`) })
	if _, err := db.CreateBackup(ctx, "data", "bq1-"+sfx, v, "admin"); err != nil {
		t.Fatal(err)
	}
	var qe *QuotaError
	if _, err := db.CreateBackup(ctx, "data", "bq2-"+sfx, createTestVolume(t, db, ctx, "data", "bq2v-"+sfx), "admin"); !errors.As(err, &qe) {
		t.Fatalf("over the quota: %v", err)
	}
}

func countBackups(t *testing.T, db *Postgres, project string) int64 {
	t.Helper()
	var n int64
	if err := db.pool.QueryRow(context.Background(), `SELECT count(*) FROM backups WHERE project_id = $1`, project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The line does one thing at a time: volumes being made from a backup first, then backups whose files are to go, then
// backups to copy; within each, the projects take turns, oldest first within a project.
func TestBackupWorkOrder(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	va := createTestVolume(t, db, ctx, "data", "wa-"+sfx)
	vp := createTestVolume(t, db, ctx, "platform", "wp-"+sfx)
	a1 := mustBackup(t, db, "data", "a1-"+sfx, va)
	a2 := mustBackup(t, db, "data", "a2-"+sfx, createTestVolume(t, db, ctx, "data", "wa2-"+sfx))
	p1 := mustBackup(t, db, "platform", "p1-"+sfx, vp)

	next := func() domain.BackupWork {
		t.Helper()
		w, ok, err := db.NextBackupWork(ctx)
		if err != nil || !ok {
			t.Fatalf("next: %v %v", ok, err)
		}
		return w
	}
	// Backups only: data, then platform, then data again.
	for _, want := range []string{a1.ID, p1.ID, a2.ID} {
		w := next()
		if w.Kind != "backup" || w.Backup.ID != want {
			t.Fatalf("got %s %s, want backup %s", w.Kind, w.Backup.ID, want)
		}
		if err := db.StartBackupWork(ctx, w); err != nil {
			t.Fatal(err)
		}
		// One thing at a time.
		if _, ok, err := db.NextBackupWork(ctx); ok || err != nil {
			t.Fatalf("while %s runs: %v %v", want, ok, err)
		}
		if err := db.FinishBackup(ctx, w.Backup.ID, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	// A backup to delete goes first, then the volume to fill, which goes before a backup to copy.
	a3 := mustBackup(t, db, "data", "a3-"+sfx, createTestVolume(t, db, ctx, "data", "wa3-"+sfx))
	if err := db.MarkBackupDeleting(ctx, "data", a1.ID); err != nil {
		t.Fatal(err)
	}
	if w := next(); w.Kind != "delete" || w.Backup.ID != a1.ID {
		t.Fatalf("got %s %s, want delete %s", w.Kind, w.Backup.ID, a1.ID)
	}
	restored, err := db.CreateVolumeFromBackup(ctx, "platform", "rv-"+sfx, p1)
	if err != nil {
		t.Fatal(err)
	}
	if restored.SourceBackupID != p1.ID || restored.RestoreState != domain.RestoreQueued || restored.SizeBytes != p1.SizeBytes {
		t.Fatalf("restored volume %+v", restored)
	}
	if w := next(); w.Kind != "delete" || w.Backup.ID != a1.ID {
		t.Fatalf("got %s %s, want delete %s still", w.Kind, w.Backup.ID, a1.ID)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkDelete, Backup: a1}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackupDelete(ctx, a1.ID); err != nil {
		t.Fatal(err)
	}
	if w := next(); w.Kind != "restore" || w.Volume.ID != restored.ID || w.Backup.ID != p1.ID {
		t.Fatalf("got %s %s, want restore of %s", w.Kind, w.Volume.ID, restored.ID)
	}
	_ = a3
}

func mustBackup(t *testing.T, db *Postgres, project, name string, v domain.Volume) domain.Backup {
	t.Helper()
	b, err := db.CreateBackup(context.Background(), project, name, v, "admin")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Only a ready backup makes volumes.
func TestRestoreNeedsAReadyBackup(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "rn-"+sfx)
	b := mustBackup(t, db, "platform", "rnb-"+sfx, v)
	if _, err := db.CreateVolumeFromBackup(ctx, "platform", "rnv-"+sfx, b); !errors.Is(err, ErrBackupNotReady) {
		t.Fatalf("queued backup: %v", err)
	}
}

// From the time a backup of a volume is asked for until it is copied or cancelled, the volume can be neither attached,
// nor deleted, nor reverted; and a second one is not asked for.
func TestVolumeLockedWhileBackedUp(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "lk-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "lkvm-"+sfx)
	b := mustBackup(t, db, "platform", "lkb-"+sfx, v)
	if _, err := db.CreateBackup(ctx, "platform", "lkb2-"+sfx, v, "admin"); !errors.Is(err, ErrBackupInProgress) {
		t.Fatalf("second backup: %v", err)
	}
	locked := func(when string) {
		t.Helper()
		if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: attach: %v", when, err)
		}
		if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: delete: %v", when, err)
		}
		if _, err := db.StartRevert(ctx, "platform", v.ID, "any", func(domain.Volume) error { return nil }); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: revert: %v", when, err)
		}
		if err := db.CheckVolumeFree(ctx, "platform", v.ID); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: check: %v", when, err)
		}
	}
	locked("queued")
	w, ok, err := db.NextBackupWork(ctx)
	if err != nil || !ok || w.Backup.ID != b.ID {
		t.Fatalf("next: %+v %v %v", w, ok, err)
	}
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	locked("running")
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetBackup(ctx, "platform", b.ID); got.Status != domain.BackupCancelling {
		t.Fatalf("cancelled while running: %s", got.Status)
	}
	locked("cancelling")
	// The pod is gone: a cancelled backup goes on to have its files deleted, and frees the volume.
	if err := db.FinishBackup(ctx, b.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetBackup(ctx, "platform", b.ID); got.Status != domain.BackupDeleting {
		t.Fatalf("after its pod went: %s", got.Status)
	}
	if err := db.CheckVolumeFree(ctx, "platform", v.ID); err != nil {
		t.Fatalf("free after cancel: %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach after cancel: %v", err)
	}
	// An attached volume is not backed up.
	if _, err := db.CreateBackup(ctx, "platform", "lkb3-"+sfx, mustVolume(t, db, v.ID), "admin"); !errors.Is(err, ErrVolumeAttached) {
		t.Fatalf("backup of an attached volume: %v", err)
	}
}

func mustVolume(t *testing.T, db *Postgres, id string) domain.Volume {
	t.Helper()
	v, err := db.GetVolume(context.Background(), "platform", id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A queued backup goes at once when deleted, as it has no files; the line then has nothing to do.
func TestQueuedBackupGoesAtOnce(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "qg-"+sfx)
	b := mustBackup(t, db, "platform", "qgb-"+sfx, v)
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetBackup(ctx, "platform", b.ID); !errors.Is(err, ErrBackupNotFound) {
		t.Fatalf("queued backup after delete: %v", err)
	}
	if _, ok, err := db.NextBackupWork(ctx); ok || err != nil {
		t.Fatalf("next: %v %v", ok, err)
	}
}

// A backup the line has started on cannot be started again, nor can one that was cancelled meanwhile.
func TestStartBackupWorkRaces(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v1 := createTestVolume(t, db, ctx, "platform", "r1-"+sfx)
	v2 := createTestVolume(t, db, ctx, "platform", "r2-"+sfx)
	b1 := mustBackup(t, db, "platform", "rb1-"+sfx, v1)
	b2 := mustBackup(t, db, "platform", "rb2-"+sfx, v2)
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b1}); err != nil {
		t.Fatal(err)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b2}); !errors.Is(err, ErrBackupLineBusy) {
		t.Fatalf("second at once: %v", err)
	}
	if err := db.FinishBackup(ctx, b1.ID, []domain.BackupDisk{{File: "disk-0.img.zst", SizeBytes: 1 << 30, FileBytes: 1234}}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetBackup(ctx, "platform", b1.ID)
	if got.Status != domain.BackupReady || got.StoredBytes != 1234 || len(got.Disks) != 1 || got.FinishedAt == nil {
		t.Fatalf("ready backup %+v", got)
	}
	if err := db.MarkBackupDeleting(ctx, "platform", b2.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b2}); !errors.Is(err, ErrBackupWorkGone) {
		t.Fatalf("cancelled meanwhile: %v", err)
	}
	if cur, err := db.CurrentBackupWork(ctx); cur.Busy || err != nil {
		t.Fatalf("line after a refused start: %v %v", cur.Busy, err)
	}
}

// A volume being made from a backup cannot be attached until it is filled, and the backup cannot go meanwhile. A
// failed one can be deleted; one being filled is cancelled first.
func TestRestoredVolumeWaitsToBeFilled(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	src := createTestVolume(t, db, ctx, "platform", "rs-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "rsvm-"+sfx)
	b := mustBackup(t, db, "platform", "rsb-"+sfx, src)
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.zst"}}, ""); err != nil {
		t.Fatal(err)
	}
	v, err := db.CreateVolumeFromBackup(ctx, "platform", "rsv-"+sfx, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("attach while queued: %v", err)
	}
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); !errors.Is(err, ErrBackupInUse) {
		t.Fatalf("delete the backup: %v", err)
	}
	if _, err := db.CreateBackup(ctx, "platform", "rsb2-"+sfx, v, "admin"); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("backup of a volume not filled: %v", err)
	}
	w, ok, err := db.NextBackupWork(ctx)
	if err != nil || !ok || w.Kind != BackupWorkRestore || w.Volume.ID != v.ID {
		t.Fatalf("next: %+v %v %v", w, ok, err)
	}
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("delete while filled: %v", err)
	}
	if got, err := db.CancelRestore(ctx, "platform", v.ID); err != nil || got.RestoreState != domain.RestoreCancelling {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	if err := db.FinishRestore(ctx, v.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := mustVolume(t, db, v.ID); got.RestoreState != domain.RestoreFailed || got.RestoreError != RestoreCancelled {
		t.Fatalf("a cancelled restore that ended: %q %q", got.RestoreState, got.RestoreError)
	}
	if cur, _ := db.CurrentBackupWork(ctx); cur.Busy {
		t.Fatal("line still busy")
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); err != nil {
		t.Fatalf("delete once its pod is gone: %v", err)
	}
	// A restore that ends well leaves a volume like any other.
	v2, err := db.CreateVolumeFromBackup(ctx, "platform", "rsv2-"+sfx, b)
	if err != nil {
		t.Fatal(err)
	}
	w, _, _ = db.NextBackupWork(ctx)
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishRestore(ctx, v2.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := mustVolume(t, db, v2.ID); got.RestoreState != "" || got.SourceBackupID != b.ID {
		t.Fatalf("filled volume %+v", got)
	}
	if err := db.AttachVolume(ctx, "platform", v2.ID, vm.ID); err != nil {
		t.Fatalf("attach once filled: %v", err)
	}
}

// What a check of the store finds is told only when the store carries the mark kept here.
func TestStoreCheck(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "sc-"+sfx)
	ready := func(name string) domain.Backup {
		b := mustBackup(t, db, "platform", name, v)
		if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
			t.Fatal(err)
		}
		if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.zst"}}, ""); err != nil {
			t.Fatal(err)
		}
		return b
	}
	here, gone := ready("sch-"+sfx), ready("scg-"+sfx)
	state := func(b domain.Backup) string {
		t.Helper()
		got, err := db.GetBackup(ctx, "platform", b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.StoreState
	}
	found := StoreCheck{StoreID: "store-a", FreeBytes: 10, TotalBytes: 100, Present: map[string]bool{"platform/" + here.ID: true}}
	// No mark kept yet: nothing is known.
	if err := db.RecordStoreCheck(ctx, found, ""); err != nil {
		t.Fatal(err)
	}
	if state(here) != "" || state(gone) != "" {
		t.Fatalf("without a mark: %q %q", state(here), state(gone))
	}
	if kept, err := db.AdoptStoreID(ctx, "store-a"); err != nil || kept != "store-a" {
		t.Fatalf("adopt: %q %v", kept, err)
	}
	if kept, _ := db.AdoptStoreID(ctx, "store-b"); kept != "store-a" {
		t.Fatalf("a second mark replaced the first: %q", kept)
	}
	if err := db.RecordStoreCheck(ctx, found, ""); err != nil {
		t.Fatal(err)
	}
	if state(here) != domain.BackupInStore || state(gone) != domain.BackupNotStore {
		t.Fatalf("with the mark: %q %q", state(here), state(gone))
	}
	s, _ := db.GetBackupStore(ctx)
	if s.FreeBytes != 10 || s.TotalBytes != 100 || s.CheckError != "" || s.CheckedAt == nil {
		t.Fatalf("store %+v", s)
	}
	// Another store, or a failed check, makes every one unknown again.
	other := found
	other.StoreID = "store-b"
	if err := db.RecordStoreCheck(ctx, other, ""); err != nil {
		t.Fatal(err)
	}
	if state(here) != "" || state(gone) != "" {
		t.Fatalf("another store: %q %q", state(here), state(gone))
	}
	if s, _ := db.GetBackupStore(ctx); s.CheckError == "" || s.FreeBytes != 10 {
		t.Fatalf("another store %+v", s)
	}
	if err := db.RecordStoreCheck(ctx, found, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordStoreCheck(ctx, StoreCheck{}, "the pod did not start"); err != nil {
		t.Fatal(err)
	}
	if state(here) != "" {
		t.Fatalf("failed check: %q", state(here))
	}
}

// The store keeps when a check last read it, mark and all: a failed check or another store leaves that as it was. A
// check that went well under a version that did not keep it counts too.
func TestTheStoreKeepsWhenItWasLastRead(t *testing.T) {
	db, ctx, _ := backupTestDB(t)
	if _, err := db.AdoptStoreID(ctx, "store-a"); err != nil {
		t.Fatal(err)
	}
	readAt := func() *time.Time {
		t.Helper()
		s, err := db.GetBackupStore(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s.ReadAt
	}
	exec(t, db, `UPDATE backup_store SET checked_at = NULL`)
	if at := readAt(); at != nil {
		t.Fatalf("never read: %v", at)
	}
	if err := db.RecordStoreCheck(ctx, StoreCheck{StoreID: "store-a"}, ""); err != nil {
		t.Fatal(err)
	}
	read := readAt()
	if read == nil {
		t.Fatal("a check that read the store is not kept")
	}
	exec(t, db, `UPDATE backup_store SET store_read_at = store_read_at - interval '2 days', checked_at = checked_at - interval '2 days'`)
	// The other store last: what that check says is looked at below.
	for _, c := range []struct {
		why   string
		check StoreCheck
	}{{"the pod did not start", StoreCheck{}}, {"", StoreCheck{StoreID: "store-b"}}} {
		if err := db.RecordStoreCheck(ctx, c.check, c.why); err != nil {
			t.Fatal(err)
		}
		if s, _ := db.GetBackupStore(ctx); s.ReadAt == nil || s.ReadAge < 47*time.Hour {
			t.Fatalf("after a check %q of %q: read %v, %v ago", c.why, c.check.StoreID, s.ReadAt, s.ReadAge)
		}
	}
	if s, _ := db.GetBackupStore(ctx); s.CheckError != StoreNotThisOne {
		t.Fatalf("another store: %q", s.CheckError)
	}
	// As a version before it left the row: the last check went well, and when the store was read is not kept.
	exec(t, db, `UPDATE backup_store SET store_read_at = NULL, check_error = '', checked_at = now() - interval '1 hour'`)
	if s, _ := db.GetBackupStore(ctx); s.ReadAt == nil || s.ReadAge < 59*time.Minute || s.ReadAge > 61*time.Minute {
		t.Fatalf("a check that went well before: read %v, %v ago", s.ReadAt, s.ReadAge)
	}
}

// The slot keeps what the line knows of its work across restarts of the API: whether its Job was started, how far it
// got, and how it ended, which is kept before the Job, and its log, go.
func TestLineRemembersItsWork(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "lm-"+sfx)
	b := mustBackup(t, db, "platform", "lmb-"+sfx, v)
	w, _, _ := db.NextBackupWork(ctx)
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	cur, err := db.CurrentBackupWork(ctx)
	if err != nil || !cur.Busy || cur.Kind != BackupWorkBackup || cur.ID != b.ID || cur.Started || cur.OutcomeSet || cur.Backup.ID != b.ID {
		t.Fatalf("after start %+v %v", cur, err)
	}
	if err := db.MarkWorkStarted(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordWorkProgress(ctx, b.ID, 1<<20); err != nil {
		t.Fatal(err)
	}
	cur, _ = db.CurrentBackupWork(ctx)
	got, _ := db.GetBackup(ctx, "platform", b.ID)
	if !cur.Started || cur.Progress != 1<<20 || cur.ProgressAge > time.Minute || got.ProgressBytes != 1<<20 {
		t.Fatalf("progress %+v %+v", cur, got)
	}
	// Progress that does not grow does not move the time.
	exec(t, db, `UPDATE backup_store SET work_progress_at = work_progress_at - interval '1 hour'`)
	db.RecordWorkProgress(ctx, b.ID, 1<<20)
	if cur, _ = db.CurrentBackupWork(ctx); cur.ProgressAge < time.Hour {
		t.Fatalf("the time moved without progress: %s", cur.ProgressAge)
	}
	if err := db.SetWorkOutcome(ctx, b.ID, "", `{"version":1}`); err != nil {
		t.Fatal(err)
	}
	// A second outcome does not replace the first.
	db.SetWorkOutcome(ctx, b.ID, "stalled", "")
	cur, _ = db.CurrentBackupWork(ctx)
	if !cur.OutcomeSet || cur.Failure != "" || cur.Result != `{"version":1}` || cur.OutcomeAge > time.Minute {
		t.Fatalf("outcome %+v", cur)
	}
	// Another work's id changes nothing.
	if err := db.SetWorkOutcome(ctx, "other", "x", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if cur, _ := db.CurrentBackupWork(ctx); cur.Busy {
		t.Fatalf("after finish %+v", cur)
	}
}

// A restore's work carries its volume and backup; a check takes the slot like any work.
func TestLineWorkOfRestoreAndCheck(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "lw-"+sfx)
	b := mustBackup(t, db, "platform", "lwb-"+sfx, v)
	db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b})
	db.FinishBackup(ctx, b.ID, nil, "")
	restored, err := db.CreateVolumeFromBackup(ctx, "platform", "lwv-"+sfx, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartCheckWork(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := db.StartCheckWork(ctx, false); !errors.Is(err, ErrBackupLineBusy) {
		t.Fatalf("second check: %v", err)
	}
	if _, ok, _ := db.NextBackupWork(ctx); ok {
		t.Fatal("next while checking")
	}
	cur, _ := db.CurrentBackupWork(ctx)
	if cur.Kind != BackupWorkCheck || cur.ID != BackupCheckMark {
		t.Fatalf("check %+v", cur)
	}
	if err := db.FinishCheck(ctx); err != nil {
		t.Fatal(err)
	}
	w, ok, err := db.NextBackupWork(ctx)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	db.StartBackupWork(ctx, w)
	cur, _ = db.CurrentBackupWork(ctx)
	if cur.Kind != BackupWorkRestore || cur.ID != restored.ID || cur.Volume.ID != restored.ID || cur.Backup.ID != b.ID {
		t.Fatalf("restore %+v", cur)
	}
}

// A delete that failed waits before its next turn, and a queued restore can fail without taking the slot.
func TestLineWaitsAfterAFailedDelete(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "fd-"+sfx)
	b := mustBackup(t, db, "platform", "fdb-"+sfx, v)
	db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b})
	db.FinishBackup(ctx, b.ID, nil, "")
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	w, _, _ := db.NextBackupWork(ctx)
	db.StartBackupWork(ctx, w)
	if err := db.FailBackupDelete(ctx, b.ID, "the pod did not start"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.NextBackupWork(ctx); ok {
		t.Fatal("a failed delete came straight back")
	}
	exec(t, db, `UPDATE backups SET retry_at = now() - interval '1 second' WHERE id = '`+b.ID+`'`)
	if w, ok, _ := db.NextBackupWork(ctx); !ok || w.Backup.ID != b.ID {
		t.Fatal("a failed delete did not come back")
	}
	b2 := mustBackup(t, db, "platform", "fdb2-"+sfx, createTestVolume(t, db, ctx, "platform", "fd2-"+sfx))
	db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b2})
	db.FinishBackup(ctx, b2.ID, nil, "")
	rv, _ := db.CreateVolumeFromBackup(ctx, "platform", "fdv-"+sfx, b2)
	if err := db.FailQueuedRestore(ctx, rv.ID, "the blank disk failed"); err != nil {
		t.Fatal(err)
	}
	if got := mustVolume(t, db, rv.ID); got.RestoreState != domain.RestoreFailed || got.RestoreError != "the blank disk failed" {
		t.Fatalf("%+v", got)
	}
}

// readyStoreBackup makes a backup the line has copied.
func readyStoreBackup(t *testing.T, db *Postgres, ctx context.Context, name string) domain.Backup {
	t.Helper()
	src := createTestVolume(t, db, ctx, "platform", name+"-src")
	b := mustBackup(t, db, "platform", name, src)
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}}, ""); err != nil {
		t.Fatal(err)
	}
	return b
}

// A volume that may hold data it was not filled with, as found by the mover, or one whose fill vanished, is held: kept,
// not attachable, until its owner keeps it as it is or deletes it.
func TestHeldRestoreKeepsTheVolume(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	b := readyStoreBackup(t, db, ctx, "hb-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "hvm-"+sfx)
	v, err := db.CreateVolumeFromBackup(ctx, "platform", "hv-"+sfx, b)
	if err != nil {
		t.Fatal(err)
	}
	w, _, _ := db.NextBackupWork(ctx)
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := db.HoldRestore(ctx, v.ID, "the volume already holds data"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := db.CurrentBackupWork(ctx); cur.Busy {
		t.Fatal("line still busy")
	}
	got := mustVolume(t, db, v.ID)
	if got.RestoreState != domain.RestoreHeld || got.RestoreError != "the volume already holds data" {
		t.Fatalf("held %q %q", got.RestoreState, got.RestoreError)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("attach a held volume: %v", err)
	}
	if err := db.CheckVolumeFree(ctx, "platform", v.ID); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("change a held volume: %v", err)
	}
	if _, err := db.AcceptRestore(ctx, "platform", "platform-nope"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("keep another: %v", err)
	}
	kept, err := db.AcceptRestore(ctx, "platform", v.ID)
	if err != nil || kept.RestoreState != "" || kept.RestoreError != "" {
		t.Fatalf("keep it: %+v %v", kept, err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach once kept: %v", err)
	}
	// Only a held volume is kept as it is: a waiting one is not.
	v2, _ := db.CreateVolumeFromBackup(ctx, "platform", "hv2-"+sfx, b)
	if _, err := db.AcceptRestore(ctx, "platform", v2.ID); !errors.Is(err, ErrVolumeRestoring) {
		t.Fatalf("keep a waiting one: %v", err)
	}
	// One held while it waits, as its disk is found attached, can be deleted.
	if err := db.HoldQueuedRestore(ctx, v2.ID, "attached"); err != nil {
		t.Fatal(err)
	}
	if got := mustVolume(t, db, v2.ID); got.RestoreState != domain.RestoreHeld {
		t.Fatalf("held while waiting: %q", got.RestoreState)
	}
	if err := db.DeleteVolume(ctx, "platform", v2.ID, noCluster); err != nil {
		t.Fatalf("delete a held volume: %v", err)
	}
}

// The line can pass over restores whose disks are not ready, and take what comes after them.
func TestNextBackupWorkSkips(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	b := readyStoreBackup(t, db, ctx, "sb-"+sfx)
	first, _ := db.CreateVolumeFromBackup(ctx, "platform", "s1-"+sfx, b)
	second, _ := db.CreateVolumeFromBackup(ctx, "platform", "s2-"+sfx, b)
	if w, ok, err := db.NextBackupWork(ctx); err != nil || !ok || w.Volume.ID != first.ID {
		t.Fatalf("first: %+v %v %v", w.Volume.ID, ok, err)
	}
	if w, ok, err := db.NextBackupWork(ctx, first.ID); err != nil || !ok || w.Volume.ID != second.ID || w.Age < 0 || w.Age > time.Minute {
		t.Fatalf("second: %+v %v %v %v", w.Volume.ID, w.Age, ok, err)
	}
	src := createTestVolume(t, db, ctx, "platform", "sq-"+sfx)
	queued := mustBackup(t, db, "platform", "sq-"+sfx, src)
	if w, ok, err := db.NextBackupWork(ctx, first.ID, second.ID); err != nil || !ok || w.Kind != BackupWorkBackup || w.Backup.ID != queued.ID {
		t.Fatalf("after both: %+v %v %v", w, ok, err)
	}
	restores, err := db.ListUnfinishedRestores(ctx)
	if err != nil || len(restores) != 2 || restores[0].ID != first.ID {
		t.Fatalf("unfinished restores %d %v", len(restores), err)
	}
}

// A backup a volume is being made from says which volume keeps it.
func TestBackupInUseNamesTheVolume(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	b := readyStoreBackup(t, db, ctx, "ub-"+sfx)
	if _, err := db.CreateVolumeFromBackup(ctx, "platform", "uv-"+sfx, b); err != nil {
		t.Fatal(err)
	}
	err := db.MarkBackupDeleting(ctx, "platform", b.ID)
	if !errors.Is(err, ErrBackupInUse) || !strings.Contains(err.Error(), "uv-"+sfx) {
		t.Fatalf("delete: %v", err)
	}
}

// The line takes turns between projects across restores and backups: a project whose volumes wait to be filled one
// after the other does not hold back another's backup. A backup to delete still goes before a backup to copy.
func TestLineTakesTurnsBetweenProjects(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	ready := func(project, name string) domain.Backup {
		t.Helper()
		b := mustBackup(t, db, project, name, createTestVolume(t, db, ctx, project, name+"-src"))
		if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
			t.Fatal(err)
		}
		if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}}, ""); err != nil {
			t.Fatal(err)
		}
		return b
	}
	d := ready("data", "td-"+sfx)
	old := ready("platform", "tp-"+sfx)
	exec(t, db, `UPDATE backup_store SET last_project = ''`)
	for i := range 3 {
		if _, err := db.CreateVolumeFromBackup(ctx, "data", fmt.Sprintf("tr%d-%s", i, sfx), d); err != nil {
			t.Fatal(err)
		}
	}
	waiting := mustBackup(t, db, "platform", "tw-"+sfx, createTestVolume(t, db, ctx, "platform", "tw-src-"+sfx))
	take := func() domain.BackupWork {
		t.Helper()
		w, ok, err := db.NextBackupWork(ctx)
		if err != nil || !ok {
			t.Fatalf("next: %v %v", ok, err)
		}
		if err := db.StartBackupWork(ctx, w); err != nil {
			t.Fatal(err)
		}
		switch w.Kind {
		case BackupWorkRestore:
			err = db.FinishRestore(ctx, w.Volume.ID, "")
		case BackupWorkDelete:
			err = db.FinishBackupDelete(ctx, w.Backup.ID)
		default:
			err = db.FinishBackup(ctx, w.Backup.ID, nil, "")
		}
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	if w := take(); w.Kind != BackupWorkRestore || w.Volume.ProjectID != "data" {
		t.Fatalf("first: %s of %s", w.Kind, w.Backup.ProjectID)
	}
	// Another project's backup to delete goes first: it frees space for the copy that is its turn.
	if err := db.MarkBackupDeleting(ctx, "platform", old.ID); err != nil {
		t.Fatal(err)
	}
	if w := take(); w.Kind != BackupWorkDelete || w.Backup.ID != old.ID {
		t.Fatalf("second: %s %s, want delete %s", w.Kind, w.Backup.ID, old.ID)
	}
	if w := take(); w.Kind != BackupWorkBackup || w.Backup.ID != waiting.ID {
		t.Fatalf("third: %s %s, want backup %s", w.Kind, w.Backup.ID, waiting.ID)
	}
	if w := take(); w.Kind != BackupWorkRestore || w.Volume.ProjectID != "data" {
		t.Fatalf("fourth: %s of %s", w.Kind, w.Backup.ProjectID)
	}
}
