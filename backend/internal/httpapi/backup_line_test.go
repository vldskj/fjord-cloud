package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// ownTestDB is a database of the test's own: the backup line is the whole database's.
func ownTestDB(t *testing.T) (*storepkg.Postgres, string) {
	t.Helper()
	admin := os.Getenv("FJORD_STORE_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("FJORD_STORE_TEST_DATABASE_URL is required")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	name := fmt.Sprintf("backup_line_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	at, _ := url.Parse(admin)
	at.Path = "/" + name
	db, err := storepkg.NewPostgres(at.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	return db, at.String()
}

// fakeMover runs no pod: each Job is what the test says of it.
type fakeMover struct {
	mu       sync.Mutex
	jobs     map[string]*kubevirt.MoverState
	started  []string
	reserves []int64
	// stuck Jobs do not go when removed, as a pod on an NFS server that does not answer.
	stuck   map[string]bool
	storage string
	failTo  error
	// storeIDs holds the store mark each copy was told to check.
	storeIDs []string
	// stateErr makes State fail, as for a pod whose log cannot be read.
	stateErr error
	// removeErr makes Remove fail, as when the cluster does not answer.
	removeErr error
	// disksStorage is what DisksStorage tells, read diskReads times.
	disksStorage string
	diskReads    int
	// disksHang has DisksStorage wait for its context, as a cluster that takes the connection and does not answer.
	disksHang bool
}

func newFakeMover() *fakeMover {
	return &fakeMover{jobs: map[string]*kubevirt.MoverState{}, stuck: map[string]bool{}, storage: kubevirt.StoreSameStorage,
		disksStorage: kubevirt.StoreStorageUnknown}
}

func (f *fakeMover) add(kind, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failTo != nil {
		return "", f.failTo
	}
	name := kubevirt.MoverJobName(kind, id)
	if _, ok := f.jobs[name]; !ok {
		f.jobs[name] = &kubevirt.MoverState{}
		f.started = append(f.started, kind+" "+id)
	}
	return name, nil
}

func (f *fakeMover) StartBackup(_ context.Context, b domain.Backup, reserve int64, storeID string) (string, error) {
	f.reserves = append(f.reserves, reserve)
	f.storeIDs = append(f.storeIDs, storeID)
	return f.add("backup", b.ID)
}
func (f *fakeMover) StartRestore(_ context.Context, _ domain.Backup, v domain.Volume, storeID string) (string, error) {
	f.storeIDs = append(f.storeIDs, storeID)
	return f.add("restore", v.ID)
}
func (f *fakeMover) StartVMRestore(_ context.Context, _ domain.Backup, vm domain.VirtualMachine, _ []domain.Volume, storeID string) (string, error) {
	f.storeIDs = append(f.storeIDs, storeID)
	return f.add("restorevm", vm.ID)
}
func (f *fakeMover) StartDelete(_ context.Context, b domain.Backup, storeID string) (string, error) {
	f.storeIDs = append(f.storeIDs, storeID)
	return f.add("delete", b.ID)
}
func (f *fakeMover) StartCheck(_ context.Context, mark bool) (string, error) {
	if mark {
		return f.add("check", "mark")
	}
	return f.add("check", "read")
}
func (f *fakeMover) State(_ context.Context, name string) (kubevirt.MoverState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stateErr != nil {
		return kubevirt.MoverState{}, f.stateErr
	}
	if s, ok := f.jobs[name]; ok {
		return *s, nil
	}
	return kubevirt.MoverState{Gone: true}, nil
}
func (f *fakeMover) Remove(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return false, f.removeErr
	}
	if f.stuck[name] {
		return false, nil
	}
	delete(f.jobs, name)
	return true, nil
}
func (f *fakeMover) StoreStorage(context.Context, string) string { return f.storage }

func (f *fakeMover) DisksStorage(ctx context.Context) (string, string) {
	f.mu.Lock()
	f.diskReads++
	storage, hang := f.disksStorage, f.disksHang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return kubevirt.StoreStorageUnknown, "the cluster did not answer"
	}
	if storage == kubevirt.StoreStorageUnknown {
		return storage, "the storage class is not NFS"
	}
	return storage, ""
}

// set changes what a Job says.
func (f *fakeMover) set(kind, id string, change func(*kubevirt.MoverState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.jobs[kubevirt.MoverJobName(kind, id)]
	if !ok {
		panic("no job " + kind + " " + id)
	}
	change(s)
}

const markResult = `{"storeId":"0123456789abcdef0123456789abcdef","present":[],"freeBytes":100,"totalBytes":1000}`

type lineTest struct {
	t      *testing.T
	ctx    context.Context
	db     *storepkg.Postgres
	sql    *pgx.Conn
	mover  *fakeMover
	states fakeVolumeStates
	prov   *recordingProvisioner
	line   *BackupLine
}

func newLineTest(t *testing.T) *lineTest {
	db, at := ownTestDB(t)
	conn, err := pgx.Connect(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	lt := &lineTest{t: t, ctx: context.Background(), db: db, sql: conn, mover: newFakeMover(), states: fakeVolumeStates{},
		prov: &recordingProvisioner{}}
	lt.line = NewBackupLine(lt.db, lt.mover, lt.states, lt.prov, 0)
	return lt
}

// later moves what the line knows back by d, as if d had passed.
func (lt *lineTest) later(d time.Duration) {
	lt.t.Helper()
	if _, err := lt.sql.Exec(lt.ctx, `UPDATE backup_store SET work_progress_at = work_progress_at - $1::interval,
  work_outcome_at = work_outcome_at - $1::interval, checked_at = checked_at - $1::interval,
  store_read_at = store_read_at - $1::interval`, fmt.Sprintf("%d seconds", int(d.Seconds()))); err != nil {
		lt.t.Fatal(err)
	}
}

// older makes a volume as old as d, by the database's clock.
func (lt *lineTest) older(id string, d time.Duration) {
	lt.t.Helper()
	if _, err := lt.sql.Exec(lt.ctx, `UPDATE volumes SET created_at = created_at - $1::interval WHERE id = $2`,
		fmt.Sprintf("%d seconds", int(d.Seconds())), id); err != nil {
		lt.t.Fatal(err)
	}
}

func (lt *lineTest) round() {
	lt.t.Helper()
	if err := lt.line.round(lt.ctx); err != nil {
		lt.t.Fatalf("round: %v", err)
	}
}

// marked runs the first check, which marks the store.
func (lt *lineTest) marked() {
	lt.t.Helper()
	lt.round()
	lt.mover.set("check", "mark", func(s *kubevirt.MoverState) { s.Done, s.Result = true, markResult })
	lt.round()
	if s, _ := lt.db.GetBackupStore(lt.ctx); s.StoreID != "0123456789abcdef0123456789abcdef" || s.CheckError != "" {
		lt.t.Fatalf("store after the first check %+v", s)
	}
}

func (lt *lineTest) volume(name string) domain.Volume {
	lt.t.Helper()
	v, err := lt.db.CreateVolume(lt.ctx, "platform", domain.CreateVolumeInput{Name: name, SizeGiB: 1})
	if err != nil {
		lt.t.Fatal(err)
	}
	lt.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	return v
}

func (lt *lineTest) backup(name string, v domain.Volume) domain.Backup {
	lt.t.Helper()
	b, err := lt.db.CreateBackup(lt.ctx, "platform", name, v, "admin")
	if err != nil {
		lt.t.Fatal(err)
	}
	return b
}

func (lt *lineTest) status(b domain.Backup) domain.Backup {
	lt.t.Helper()
	got, err := lt.db.GetBackup(lt.ctx, "platform", b.ID)
	if err != nil {
		lt.t.Fatal(err)
	}
	return got
}

const manifest = `{"version":1,"disks":[{"file":"disk-0.img.gz","sizeBytes":1073741824,"diskSha256":"aa","fileBytes":4096,"fileSha256":"bb"}]}`

// The first round checks the store and marks it; a backup then runs to the end, and its disks come from the result.
func TestLineBacksUpAVolume(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	v := lt.volume("data")
	b := lt.backup("data-1", v)
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupRunning {
		t.Fatalf("after its turn: %s", got.Status)
	}
	if lt.mover.reserves[0] != 20 {
		t.Fatalf("reserve on the disks' storage: %v", lt.mover.reserves)
	}
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Progress = 1 << 29 })
	lt.round()
	if got := lt.status(b); got.ProgressBytes != 1<<29 {
		t.Fatalf("progress %d", got.ProgressBytes)
	}
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	lt.round()
	got := lt.status(b)
	if got.Status != domain.BackupReady || got.StoredBytes != 4096 || len(got.Disks) != 1 || got.Disks[0].DiskSHA256 != "aa" {
		t.Fatalf("ready %+v", got)
	}
	if cur, _ := lt.db.CurrentBackupWork(lt.ctx); cur.Busy {
		t.Fatal("slot still taken")
	}
	if len(lt.mover.jobs) != 0 {
		t.Fatalf("jobs left %v", lt.mover.jobs)
	}
}

// On another storage the reserve is smaller; a set one wins over both.
func TestLineReserve(t *testing.T) {
	lt := newLineTest(t)
	lt.mover.storage = kubevirt.StoreOtherStorage
	lt.marked()
	lt.backup("a", lt.volume("a"))
	lt.round()
	lt.line.reservePercent = 33
	lt.mover.set("backup", mustCurrent(lt).ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	lt.round()
	lt.backup("b", lt.volume("b"))
	lt.round()
	if fmt.Sprint(lt.mover.reserves) != "[5 33]" {
		t.Fatalf("reserves %v", lt.mover.reserves)
	}
}

func mustCurrent(lt *lineTest) storepkg.LineWork {
	lt.t.Helper()
	cur, err := lt.db.CurrentBackupWork(lt.ctx)
	if err != nil || !cur.Busy {
		lt.t.Fatalf("current %+v %v", cur, err)
	}
	return cur
}

// A Job that fails, one that makes no progress for ten minutes, and one that goes away all fail their backup.
func TestLineFailures(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	failed := lt.backup("f", lt.volume("f"))
	lt.round()
	lt.mover.set("backup", failed.ID, func(s *kubevirt.MoverState) { s.Failed, s.Message = true, "the backup store has no room for this disk" })
	lt.round()
	if got := lt.status(failed); got.Status != domain.BackupFailed || got.StatusMessage != "the backup store has no room for this disk" {
		t.Fatalf("failed %+v", got)
	}
	wantReason(t, 334, lt.status(failed).StatusReason, "STORE_FULL")
	stalled := lt.backup("s", lt.volume("s"))
	lt.round()
	lt.round()
	lt.later(11 * time.Minute)
	lt.round()
	if got := lt.status(stalled); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "no progress") {
		t.Fatalf("stalled %+v", got)
	}
	wantReason(t, 342, lt.status(stalled).StatusReason, "STALLED")
	// One whose pod never started says why it waited.
	waiting := lt.backup("w", lt.volume("w"))
	lt.round()
	lt.mover.set("backup", waiting.ID, func(s *kubevirt.MoverState) { s.Waiting = "CreateContainerConfigError" })
	lt.round()
	lt.later(11 * time.Minute)
	lt.round()
	if got := lt.status(waiting); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "its pod did not start (CreateContainerConfigError)") {
		t.Fatalf("waiting %+v", got)
	}
	wantReason(t, 352, lt.status(waiting).StatusReason, "POD_NOT_STARTED")
	vanished := lt.backup("g", lt.volume("g"))
	lt.round()
	lt.mover.Remove(lt.ctx, kubevirt.MoverJobName("backup", vanished.ID))
	lt.round()
	if got := lt.status(vanished); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "went away") {
		t.Fatalf("vanished %+v", got)
	}
	wantReason(t, 359, lt.status(vanished).StatusReason, "JOB_GONE")
	// A volume that is not available when its turn comes is not copied.
	busy := lt.volume("busy")
	nb := lt.backup("busy-1", busy)
	lt.states[busy.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeMissing, Message: "the disk is gone"}
	lt.round()
	lt.round()
	if got := lt.status(nb); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "Missing") {
		t.Fatalf("missing volume %+v", got)
	}
	wantReason(t, 368, lt.status(nb).StatusReason, "DISK_NOT_AVAILABLE")
	for _, s := range lt.mover.started {
		if s == "backup "+nb.ID {
			t.Fatal("a Job was made for a volume that is not there")
		}
	}
}

// A cancelled backup stops its Job, and the line waits for the pod to be gone before it frees the volume and goes on;
// then its files are deleted, and the row goes.
func TestLineCancelWaitsForThePod(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	v := lt.volume("c")
	b := lt.backup("c-1", v)
	other := lt.backup("o-1", lt.volume("o"))
	lt.round()
	if err := lt.db.MarkBackupDeleting(lt.ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	lt.mover.stuck[kubevirt.MoverJobName("backup", b.ID)] = true
	lt.round()
	lt.later(11 * time.Minute)
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupCancelling {
		t.Fatalf("while its pod stays %s", got.Status)
	}
	if cur := mustCurrent(lt); cur.ID != b.ID {
		t.Fatalf("the line went on: %s", cur.ID)
	}
	if !lt.line.Status().Stuck {
		t.Fatal("not told as stuck")
	}
	if err := lt.db.CheckVolumeFree(lt.ctx, "platform", v.ID); !errors.Is(err, storepkg.ErrBackupInProgress) {
		t.Fatalf("volume freed while the pod stays: %v", err)
	}
	delete(lt.mover.stuck, kubevirt.MoverJobName("backup", b.ID))
	lt.round()
	if lt.line.Status().Stuck {
		t.Fatal("still stuck")
	}
	if got := lt.status(b); got.Status != domain.BackupDeleting {
		t.Fatalf("after its pod went %s", got.Status)
	}
	// Deleting its files goes before the next backup.
	lt.round()
	if cur := mustCurrent(lt); cur.Kind != storepkg.BackupWorkDelete || cur.ID != b.ID {
		t.Fatalf("next %+v", cur)
	}
	lt.mover.set("delete", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, "{}" })
	lt.round()
	if _, err := lt.db.GetBackup(lt.ctx, "platform", b.ID); !errors.Is(err, storepkg.ErrBackupNotFound) {
		t.Fatalf("row after delete: %v", err)
	}
	lt.round()
	if cur := mustCurrent(lt); cur.ID != other.ID {
		t.Fatalf("next %+v", cur)
	}
}

// A volume made from a backup waits for its blank disk, is filled, and can then be used; a cancelled one is deleted.
func TestLineRestores(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.backup("r", lt.volume("r"))
	lt.round()
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	lt.round()
	b = lt.status(b)
	v, err := lt.db.CreateVolumeFromBackup(lt.ctx, "platform", "restored", b)
	if err != nil {
		t.Fatal(err)
	}
	lt.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	lt.round()
	if cur, _ := lt.db.CurrentBackupWork(lt.ctx); cur.Busy {
		t.Fatal("started before the blank disk was made")
	}
	lt.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	lt.round()
	lt.mover.set("restore", v.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, "{}" })
	lt.round()
	got, _ := lt.db.GetVolume(lt.ctx, "platform", v.ID)
	if got.RestoreState != "" {
		t.Fatalf("filled volume %+v", got)
	}
	// One whose blank disk failed fails without a Job.
	bad, _ := lt.db.CreateVolumeFromBackup(lt.ctx, "platform", "bad", b)
	lt.states[bad.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeFailed, Message: "no space"}
	lt.round()
	if got, _ := lt.db.GetVolume(lt.ctx, "platform", bad.ID); got.RestoreState != domain.RestoreFailed || !strings.Contains(got.RestoreError, "Failed") {
		t.Fatalf("bad %+v", got)
	}
	wantReason(t, 460, func() domain.Volume { v, _ := lt.db.GetVolume(lt.ctx, "platform", bad.ID); return v }().RestoreReason, "DISK_NOT_READY")
	// A cancelled one is deleted once its pod is gone, in the cluster too.
	c, _ := lt.db.CreateVolumeFromBackup(lt.ctx, "platform", "cancelled", b)
	lt.states[c.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	lt.round()
	lt.mover.set("restore", c.ID, func(s *kubevirt.MoverState) { s.Blank = true })
	if _, err := lt.db.CancelRestore(lt.ctx, "platform", c.ID); err != nil {
		t.Fatal(err)
	}
	lt.round()
	if _, err := lt.db.GetVolume(lt.ctx, "platform", c.ID); !errors.Is(err, storepkg.ErrVolumeNotFound) {
		t.Fatalf("cancelled volume: %v", err)
	}
	if !slices.Contains(lt.prov.volumes.deleted, c.ID) {
		t.Fatal("its disk was not deleted")
	}
}

// A check that cannot read the store, or finds another one, makes everything unknown; checks come back every six hours.
func TestLineChecks(t *testing.T) {
	lt := newLineTest(t)
	lt.round()
	lt.mover.set("check", "mark", func(s *kubevirt.MoverState) { s.Failed, s.Message = true, "permission denied" })
	lt.round()
	if s, _ := lt.db.GetBackupStore(lt.ctx); s.CheckError != "permission denied" || s.StoreID != "" {
		t.Fatalf("failed check %+v", s)
	}
	// It is tried again after a minute, still allowed to mark.
	lt.round()
	if cur, _ := lt.db.CurrentBackupWork(lt.ctx); cur.Busy {
		t.Fatal("tried again at once")
	}
	lt.later(2 * time.Minute)
	lt.round()
	lt.mover.set("check", "mark", func(s *kubevirt.MoverState) { s.Done, s.Result = true, markResult })
	lt.round()
	lt.later(7 * time.Hour)
	lt.round()
	cur := mustCurrent(lt)
	if cur.Kind != storepkg.BackupWorkCheck || cur.ID != storepkg.BackupCheckRead {
		t.Fatalf("later check %+v", cur)
	}
	lt.mover.set("check", "read", func(s *kubevirt.MoverState) {
		s.Done, s.Result = true, `{"storeId":"ffffffffffffffffffffffffffffffff","present":[],"freeBytes":1,"totalBytes":2}`
	})
	lt.round()
	if s, _ := lt.db.GetBackupStore(lt.ctx); s.CheckError == "" || s.StoreID != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("another store %+v", s)
	}
}

// readyBackup makes a backup the line has copied.
func (lt *lineTest) readyBackup(name string) domain.Backup {
	lt.t.Helper()
	b := lt.backup(name, lt.volume(name+"-src"))
	lt.round()
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	lt.round()
	return lt.status(b)
}

func (lt *lineTest) restore(name string, b domain.Backup, status string) domain.Volume {
	lt.t.Helper()
	v, err := lt.db.CreateVolumeFromBackup(lt.ctx, "platform", name, b)
	if err != nil {
		lt.t.Fatal(err)
	}
	lt.states[v.ID] = kubevirt.VolumeState{Status: status}
	return v
}

func (lt *lineTest) volumeNow(id string) domain.Volume {
	lt.t.Helper()
	v, err := lt.db.GetVolume(lt.ctx, "platform", id)
	if err != nil {
		lt.t.Fatal(err)
	}
	return v
}

// Copies are told the store's mark, which the mover checks before it touches anything.
func TestLineTellsTheMark(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("m")
	lt.restore("m-r", b, kubevirt.VolumeAvailable)
	lt.round()
	for _, id := range lt.mover.storeIDs {
		if id != "0123456789abcdef0123456789abcdef" {
			t.Fatalf("store IDs %v", lt.mover.storeIDs)
		}
	}
	if len(lt.mover.storeIDs) != 2 {
		t.Fatalf("store IDs %v", lt.mover.storeIDs)
	}
}

// A restore whose blank disk is not ready does not hold the line: the work after it goes. One still being made is
// waited for, a while; one not found is waited for two minutes, as it may not be asked for yet; one found attached
// may hold someone's data, and is held, never deleted.
func TestLineSkipsRestoresNotReady(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("s")
	creating := lt.restore("creating", b, kubevirt.VolumeCreating)
	missing := lt.restore("missing", b, kubevirt.VolumeMissing)
	attached := lt.restore("attached", b, kubevirt.VolumeInUse)
	ready := lt.restore("ready", b, kubevirt.VolumeAvailable)
	lt.round()
	if cur := mustCurrent(lt); cur.ID != ready.ID {
		t.Fatalf("took %s", cur.ID)
	}
	if got := lt.volumeNow(creating.ID); got.RestoreState != domain.RestoreQueued {
		t.Fatalf("creating %q", got.RestoreState)
	}
	if got := lt.volumeNow(missing.ID); got.RestoreState != domain.RestoreQueued {
		t.Fatalf("missing, young %q", got.RestoreState)
	}
	if got := lt.volumeNow(attached.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "attached") {
		t.Fatalf("attached %q %q", got.RestoreState, got.RestoreError)
	}
	wantReason(t, 580, lt.volumeNow(attached.ID).RestoreReason, "DISK_ATTACHED")
	lt.mover.set("restore", ready.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, "{}" })
	lt.round()
	lt.older(missing.ID, 3*time.Minute)
	lt.older(creating.ID, 31*time.Minute)
	lt.round()
	if got := lt.volumeNow(missing.ID); got.RestoreState != domain.RestoreFailed {
		t.Fatalf("missing, old %q", got.RestoreState)
	}
	if got := lt.volumeNow(creating.ID); got.RestoreState != domain.RestoreFailed || !strings.Contains(got.RestoreError, "Creating") {
		t.Fatalf("creating, old %q %q", got.RestoreState, got.RestoreError)
	}
	wantReason(t, 591, lt.volumeNow(creating.ID).RestoreReason, "DISK_NOT_READY")
	if slices.Contains(lt.prov.volumes.deleted, attached.ID) {
		t.Fatal("the attached volume's disk was deleted")
	}
}

// A volume the mover finds not blank, and one whose fill vanished, are held: kept as they are, never deleted, even
// when their fill was being cancelled.
func TestLineHoldsVolumesThatMayHoldData(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("h")
	refused := lt.restore("refused", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.mover.set("restore", refused.ID, func(s *kubevirt.MoverState) {
		s.Failed, s.Refused, s.Message = true, kubevirt.RefusedHasData, "the volume already holds data"
	})
	lt.round()
	if got := lt.volumeNow(refused.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "already holds data") {
		t.Fatalf("refused %q %q", got.RestoreState, got.RestoreError)
	}
	vanished := lt.restore("vanished", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.round() // its Job is started
	lt.mover.Remove(lt.ctx, kubevirt.MoverJobName("restore", vanished.ID))
	lt.round()
	if got := lt.volumeNow(vanished.ID); got.RestoreState != domain.RestoreHeld {
		t.Fatalf("vanished %q %q", got.RestoreState, got.RestoreError)
	}
	wantReason(t, 619, lt.volumeNow(vanished.ID).RestoreReason, "JOB_GONE")
	for _, id := range []string{refused.ID, vanished.ID} {
		if slices.Contains(lt.prov.volumes.deleted, id) {
			t.Fatalf("%s was deleted", id)
		}
	}
}

// A restore cancelled after it was filled, but before its pod went, is deleted as cancelled, not left failed.
func TestLineCancelAfterTheFill(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("c")
	v := lt.restore("c-r", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.mover.stuck[kubevirt.MoverJobName("restore", v.ID)] = true
	lt.mover.set("restore", v.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, "{}" })
	lt.round()
	if _, err := lt.db.CancelRestore(lt.ctx, "platform", v.ID); err != nil {
		t.Fatal(err)
	}
	delete(lt.mover.stuck, kubevirt.MoverJobName("restore", v.ID))
	lt.round()
	if _, err := lt.db.GetVolume(lt.ctx, "platform", v.ID); !errors.Is(err, storepkg.ErrVolumeNotFound) {
		t.Fatalf("volume after a late cancel: %v", err)
	}
}

// A Job that cannot be read does not hold the line for ever: after ten minutes without progress it is given up.
func TestLineGivesUpOnAJobItCannotRead(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.backup("u", lt.volume("u"))
	lt.round()
	lt.round()
	lt.mover.stateErr = errors.New("the kubelet does not answer")
	if err := lt.line.round(lt.ctx); err == nil {
		t.Fatal("no error while it cannot be read")
	}
	lt.later(11 * time.Minute)
	lt.round()
	lt.mover.stateErr = nil
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "could not be read") {
		t.Fatalf("unread %+v", got)
	}
	wantReason(t, 664, lt.status(b).StatusReason, "JOB_UNREADABLE")
}

// Members are told that the store had no room, not how big it is.
func TestLineHidesTheStoreSize(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.backup("n", lt.volume("n"))
	lt.round()
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) {
		s.Failed, s.Message = true, "the backup store has no room for this disk: 5 bytes free of 1000, 200 to keep free, 9 more to write"
	})
	lt.round()
	if got := lt.status(b); got.StatusMessage != "the backup store has no room for this disk" {
		t.Fatalf("message %q", got.StatusMessage)
	}
}

// In read-only mode the line starts nothing; it lists what it would do, by the IDs of the volumes and backups.
func TestLineInReadOnlyMode(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("ro")
	gone := lt.readyBackup("ro-d")
	v := lt.restore("ro-r", b, kubevirt.VolumeAvailable)
	queued := lt.backup("ro-q", lt.volume("ro-q"))
	if err := lt.db.MarkBackupDeleting(lt.ctx, "platform", gone.ID); err != nil {
		t.Fatal(err)
	}
	started := len(lt.mover.started)
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable("backup line")
	defer readonly.Disable()
	lt.round()
	lt.round()
	if len(lt.mover.started) != started {
		t.Fatalf("started %v", lt.mover.started[started:])
	}
	for _, id := range []string{v.ID, b.ID, queued.ID, queued.SourceID, gone.ID} {
		if !strings.Contains(out.String(), id) {
			t.Errorf("%s not listed in %q", id, out.String())
		}
	}
}

// A restore cancelled before its mover found the disk blank may be cancelled on a disk that holds data, as after the
// database was put back: the volume is held, not deleted, whether its Job runs, went away or cannot be read.
func TestLineCancelBeforeBlankHolds(t *testing.T) {
	for _, c := range []struct {
		name   string
		after  func(lt *lineTest, v domain.Volume)
		reason string
	}{
		{"reading", func(*lineTest, domain.Volume) {}, "CANCELLED_HELD"},
		{"gone", func(lt *lineTest, v domain.Volume) { lt.mover.Remove(lt.ctx, kubevirt.MoverJobName("restore", v.ID)) }, "JOB_GONE"},
		{"unread", func(lt *lineTest, _ domain.Volume) { lt.mover.stateErr = errors.New("the kubelet does not answer") }, "CANCELLED_HELD"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lt := newLineTest(t)
			lt.marked()
			b := lt.readyBackup("cb")
			v := lt.restore("cb-r", b, kubevirt.VolumeAvailable)
			lt.round()
			if _, err := lt.db.CancelRestore(lt.ctx, "platform", v.ID); err != nil {
				t.Fatal(err)
			}
			c.after(lt, v)
			lt.round()
			lt.mover.stateErr = nil
			lt.round()
			// Its copy may have begun writing after it was last read: the owner is told it may be partly filled.
			if got := lt.volumeNow(v.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "partly filled") {
				t.Fatalf("%q %q", got.RestoreState, got.RestoreError)
			}
			wantReason(t, 738, lt.volumeNow(v.ID).RestoreReason, c.reason)
			if slices.Contains(lt.prov.volumes.deleted, v.ID) {
				t.Fatal("its disk was deleted")
			}
		})
	}
}

// Once its mover found the disk blank, what is on it is ours: a cancel deletes it, and a failure leaves it failed.
func TestLineCancelAfterBlankDeletes(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("ab")
	v := lt.restore("ab-r", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.mover.set("restore", v.ID, func(s *kubevirt.MoverState) { s.Blank, s.Progress = true, 1<<20 })
	if _, err := lt.db.CancelRestore(lt.ctx, "platform", v.ID); err != nil {
		t.Fatal(err)
	}
	lt.round()
	if _, err := lt.db.GetVolume(lt.ctx, "platform", v.ID); !errors.Is(err, storepkg.ErrVolumeNotFound) || !slices.Contains(lt.prov.volumes.deleted, v.ID) {
		t.Fatalf("after a cancel: %v", err)
	}
	f := lt.restore("ab-f", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.mover.set("restore", f.ID, func(s *kubevirt.MoverState) {
		s.Blank, s.Failed, s.Message = true, true, "the volume read back is not the backup's disk"
	})
	lt.round()
	lt.round()
	if got := lt.volumeNow(f.ID); got.RestoreState != domain.RestoreFailed {
		t.Fatalf("written then failed: %q", got.RestoreState)
	}
}

// A restore that stops before its mover found the disk blank wrote nothing: the volume is held, so that its owner may
// keep what is on it, whether it failed, stalled, or its log could not be read.
func TestLineFailureBeforeBlankHolds(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("fb")
	failed := lt.restore("fb-f", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.mover.set("restore", failed.ID, func(s *kubevirt.MoverState) {
		s.Failed, s.Message = true, "the mover failed; its log could not be read"
	})
	lt.round()
	lt.round()
	if got := lt.volumeNow(failed.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "log could not be read") {
		t.Fatalf("failed: %q %q", got.RestoreState, got.RestoreError)
	}
	stalled := lt.restore("fb-s", b, kubevirt.VolumeAvailable)
	lt.round()
	lt.round()
	lt.later(11 * time.Minute)
	lt.round()
	lt.round()
	if got := lt.volumeNow(stalled.ID); got.RestoreState != domain.RestoreHeld {
		t.Fatalf("stalled: %q %q", got.RestoreState, got.RestoreError)
	}
	wantReason(t, 797, lt.volumeNow(stalled.ID).RestoreReason, "STALLED")
}

// The read-only list says what goes: a cancelled restore's volume and disk, a cancelled backup's files.
func TestLineInReadOnlyModeTellsDeletes(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("rd")
	v := lt.restore("rd-r", b, kubevirt.VolumeAvailable)
	lt.round()
	if _, err := lt.db.CancelRestore(lt.ctx, "platform", v.ID); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable("backup line")
	defer readonly.Disable()
	lt.round()
	readonly.Summarize()
	if strings.Contains(out.String(), "fill volume "+v.ID) || !strings.Contains(out.String(), "would delete volume "+v.ID) {
		t.Fatalf("%q", out.String())
	}
}

// vmBackup makes a VM with a volume, stopped, and a backup of it.
func (lt *lineTest) vmBackup(name string) (domain.VirtualMachine, domain.Backup) {
	lt.t.Helper()
	plan, err := lt.db.CreateVirtualMachine(lt.ctx, "platform", domain.CreateVirtualMachineInput{Name: name, ImageID: "platform-cirros", MachineTypeID: "small"})
	if err != nil {
		lt.t.Fatal(err)
	}
	v := lt.volume(name + "-data")
	if err := lt.db.AttachVolume(lt.ctx, "platform", v.ID, plan.VirtualMachine.ID); err != nil {
		lt.t.Fatal(err)
	}
	b, err := lt.db.CreateVMBackup(lt.ctx, "platform", name+"-1", plan.VirtualMachine.ID, "admin")
	if err != nil {
		lt.t.Fatal(err)
	}
	return plan.VirtualMachine, b
}

const twoDisks = `{"version":1,"disks":[{"file":"disk-0.img.gz","sizeBytes":2147483648,"diskSha256":"aa","fileBytes":4096,"fileSha256":"bb"},` +
	`{"file":"disk-1.img.gz","sizeBytes":1073741824,"diskSha256":"cc","fileBytes":2048,"fileSha256":"dd"}]}`

// A VM's backup is copied while the VM stays stopped: it starts only when the VM is seen stopped, holds a file for
// each of its disks, and fails when the VM is found running meanwhile.
func TestLineBacksUpAVM(t *testing.T) {
	lt := newLineTest(t)
	halted := fakeHalted{}
	lt.line.WatchVMs(halted)
	lt.marked()
	vm, b := lt.vmBackup("vbl")
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupRunning || len(lt.mover.jobs) != 0 {
		t.Fatalf("started with the VM not seen stopped: %s %q %v", got.Status, got.StatusMessage, lt.mover.jobs)
	}
	halted[vm.ID] = true
	lt.round()
	if len(lt.mover.jobs) != 1 {
		t.Fatalf("not started once stopped: %v", lt.mover.started)
	}
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "disk") {
		t.Fatalf("one file for two disks: %+v", got)
	}
	wantReason(t, 864, lt.status(b).StatusReason, "RESULT_UNREADABLE")

	vm2, b2 := lt.vmBackup("vbm")
	halted[vm2.ID] = true
	lt.round()
	lt.round()
	lt.mover.set("backup", b2.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, twoDisks })
	lt.round()
	if got := lt.status(b2); got.Status != domain.BackupReady || len(got.Disks) != 2 || got.StoredBytes != 6144 {
		t.Fatalf("ready %+v", got)
	}

	vm3, b3 := lt.vmBackup("vbr")
	halted[vm3.ID] = true
	lt.round()
	lt.round()
	if len(lt.mover.jobs) != 1 {
		t.Fatalf("not started: %v", lt.mover.jobs)
	}
	halted[vm3.ID] = false
	lt.round()
	if got := lt.status(b3); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "running") {
		t.Fatalf("the VM ran meanwhile: %+v", got)
	}
	wantReason(t, 887, lt.status(b3).StatusReason, "VM_RUNNING")
	if len(lt.mover.jobs) != 0 {
		t.Fatalf("its job is left: %v", lt.mover.jobs)
	}
}

type fakeHalted map[string]bool

func (f fakeHalted) VirtualMachineHalted(_ context.Context, vmID string) (bool, error) {
	if unreadVMs[vmID] {
		return false, errors.New("dial tcp " + clusterAddress + ":6443: cluster down")
	}
	return f[vmID], nil
}

// unreadVMs are the VMs whose state a test has the cluster fail to tell.
var unreadVMs = map[string]bool{}

// VMDiskStates says every disk is made, unless told otherwise in fakeDisks.
func (f fakeHalted) VMDiskStates(_ context.Context, vm domain.VirtualMachine, volumes []domain.Volume) ([]kubevirt.VolumeState, error) {
	states := make([]kubevirt.VolumeState, len(volumes)+1)
	for i := range states {
		states[i] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
		if st, ok := fakeDisks[fmt.Sprintf("%s/%d", vm.ID, i)]; ok {
			states[i] = st
		}
	}
	return states, nil
}

// fakeDisks holds the disk states a test sets, by VM ID and disk number.
var fakeDisks = map[string]kubevirt.VolumeState{}

// readyVMBackup is a backup of a VM with a volume, copied.
func (lt *lineTest) readyVMBackup(name string, halted fakeHalted) domain.Backup {
	lt.t.Helper()
	vm, b := lt.vmBackup(name)
	halted[vm.ID] = true
	lt.round()
	lt.round()
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, twoDisks })
	lt.round()
	if got := lt.status(b); got.Status != domain.BackupReady {
		lt.t.Fatalf("backup %+v", got)
	}
	return lt.status(b)
}

// restoreVM makes a VM from a backup, stopped.
func (lt *lineTest) restoreVM(name string, b domain.Backup, halted fakeHalted) domain.VirtualMachineProvisioningPlan {
	lt.t.Helper()
	plan, err := lt.db.CreateVMFromBackup(lt.ctx, "platform", domain.RestoreVMInput{Name: name}, b)
	if err != nil {
		lt.t.Fatal(err)
	}
	halted[plan.VirtualMachine.ID] = true
	return plan
}

func (lt *lineTest) vmRestore(id string) domain.VirtualMachine {
	lt.t.Helper()
	vm, err := lt.db.GetVirtualMachine(lt.ctx, "platform", id)
	if err != nil {
		lt.t.Fatal(err)
	}
	return vm
}

// A VM made from a backup is filled once its blank disks are made and it is stopped, by one Job for all its disks;
// one whose disk could not be made fails, one found started before or while it is filled is held, and one whose disk
// already holds data is held with that disk named.
func TestLineRestoresAVM(t *testing.T) {
	lt := newLineTest(t)
	halted := fakeHalted{}
	lt.line.WatchVMs(halted)
	lt.marked()
	b := lt.readyVMBackup("vrl", halted)

	plan := lt.restoreVM("vrl-new", b, halted)
	id := plan.VirtualMachine.ID
	fakeDisks[id+"/1"] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	lt.round()
	if got := lt.vmRestore(id); got.RestoreState != domain.RestoreQueued || len(lt.mover.jobs) != 0 {
		t.Fatalf("started before its disks were made: %+v %v", got, lt.mover.jobs)
	}
	delete(fakeDisks, id+"/1")
	lt.round()
	if got := lt.vmRestore(id); got.RestoreState != domain.RestoreRunning || len(lt.mover.jobs) != 1 {
		t.Fatalf("not started: %+v %v", got, lt.mover.started)
	}
	lt.mover.set("restorevm", id, func(s *kubevirt.MoverState) { s.Blank, s.Done = true, true })
	lt.round()
	if got := lt.vmRestore(id); got.RestoreState != "" {
		t.Fatalf("filled %+v", got)
	}
	if v, _ := lt.db.GetVolume(lt.ctx, "platform", plan.Volumes[0].ID); v.RestoreState != "" {
		t.Fatalf("its volume %+v", v)
	}

	failed := lt.restoreVM("vrl-failed", b, halted)
	fakeDisks[failed.VirtualMachine.ID+"/0"] = kubevirt.VolumeState{Status: kubevirt.VolumeFailed, Message: "no space"}
	lt.round()
	if got := lt.vmRestore(failed.VirtualMachine.ID); got.RestoreState != domain.RestoreFailed || !strings.Contains(got.RestoreError, "Failed") ||
		!strings.Contains(got.RestoreError, "root disk") {
		t.Fatalf("a disk that could not be made: %+v", got)
	}
	wantReason(t, 991, lt.vmRestore(failed.VirtualMachine.ID).RestoreReason, "DISK_NOT_READY")

	started := lt.restoreVM("vrl-started", b, halted)
	halted[started.VirtualMachine.ID] = false
	lt.round()
	if got := lt.vmRestore(started.VirtualMachine.ID); got.RestoreState != domain.RestoreHeld || len(lt.mover.jobs) != 0 {
		t.Fatalf("started before it was filled: %+v %v", got, lt.mover.jobs)
	}

	data := lt.restoreVM("vrl-data", b, halted)
	lt.round()
	lt.mover.set("restorevm", data.VirtualMachine.ID, func(s *kubevirt.MoverState) {
		s.Failed, s.Refused, s.Message = true, kubevirt.RefusedHasData, "the target already holds data, of disk 1"
	})
	lt.round()
	if got := lt.vmRestore(data.VirtualMachine.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "volume "+data.Volumes[0].Name) {
		t.Fatalf("a disk with data: %+v", got)
	}

	running := lt.restoreVM("vrl-running", b, halted)
	lt.round()
	lt.mover.set("restorevm", running.VirtualMachine.ID, func(s *kubevirt.MoverState) { s.Blank = true })
	halted[running.VirtualMachine.ID] = false
	lt.round()
	if got := lt.vmRestore(running.VirtualMachine.ID); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "running") {
		t.Fatalf("started while filled: %+v", got)
	}
	wantReason(t, 1018, lt.vmRestore(running.VirtualMachine.ID).RestoreReason, "VM_RUNNING")
	if len(lt.mover.jobs) != 0 {
		t.Fatalf("its job is left: %v", lt.mover.jobs)
	}

	cancelled := lt.restoreVM("vrl-cancel", b, halted)
	lt.round()
	lt.mover.set("restorevm", cancelled.VirtualMachine.ID, func(s *kubevirt.MoverState) { s.Blank = true })
	if _, err := lt.db.CancelVMRestore(lt.ctx, "platform", cancelled.VirtualMachine.ID); err != nil {
		t.Fatal(err)
	}
	lt.round()
	if got := lt.vmRestore(cancelled.VirtualMachine.ID); got.RestoreState != domain.RestoreFailed || got.RestoreError != storepkg.RestoreCancelled {
		t.Fatalf("cancelled after the disks were found blank: %+v", got)
	}
	wantReason(t, 1032, lt.vmRestore(cancelled.VirtualMachine.ID).RestoreReason, "CANCELLED")
}

// While whether a VM is stopped cannot be read, its backup and its filling wait; past the stall time the backup fails
// and the filling is held. A filling cancelled meanwhile is held at once.
func TestLineEndsVMWorkItCannotRead(t *testing.T) {
	lt := newLineTest(t)
	halted := fakeHalted{}
	lt.line.WatchVMs(halted)
	lt.marked()
	vm, b := lt.vmBackup("vub")
	halted[vm.ID] = true
	lt.round()
	lt.round()
	if len(lt.mover.jobs) != 1 {
		t.Fatalf("not started: %v", lt.mover.jobs)
	}
	unreadVMs[vm.ID] = true
	t.Cleanup(func() { clear(unreadVMs) })
	_ = lt.line.round(lt.ctx)
	if got := lt.status(b); got.Status != domain.BackupRunning {
		t.Fatalf("ended at the first unread round: %+v", got)
	}
	lt.later(backupStallAfter + time.Minute)
	_ = lt.line.round(lt.ctx)
	if got := lt.status(b); got.Status != domain.BackupFailed || !strings.Contains(got.StatusMessage, "could not be read") {
		t.Fatalf("not ended past the stall time: %+v", got)
	}
	wantReason(t, 1059, lt.status(b).StatusReason, "VM_STATE_UNREADABLE")
	delete(unreadVMs, vm.ID)

	ready := lt.readyVMBackup("vur", halted)
	plan := lt.restoreVM("vur-new", ready, halted)
	id := plan.VirtualMachine.ID
	lt.round()
	if len(lt.mover.jobs) != 1 {
		t.Fatalf("filling not started: %v", lt.mover.jobs)
	}
	unreadVMs[id] = true
	_ = lt.line.round(lt.ctx)
	if got := lt.vmRestore(id); got.RestoreState != domain.RestoreRunning {
		t.Fatalf("ended at the first unread round: %+v", got)
	}
	lt.later(backupStallAfter + time.Minute)
	_ = lt.line.round(lt.ctx)
	if got := lt.vmRestore(id); got.RestoreState != domain.RestoreHeld || !strings.Contains(got.RestoreError, "could not be read") {
		t.Fatalf("not held past the stall time: %+v", got)
	}
	wantReason(t, 1078, lt.vmRestore(id).RestoreReason, "VM_STATE_UNREADABLE")

	cancelled := lt.restoreVM("vur-cancel", ready, halted)
	lt.round()
	unreadVMs[cancelled.VirtualMachine.ID] = true
	if _, err := lt.db.CancelVMRestore(lt.ctx, "platform", cancelled.VirtualMachine.ID); err != nil {
		t.Fatal(err)
	}
	_ = lt.line.round(lt.ctx)
	if got := lt.vmRestore(cancelled.VirtualMachine.ID); got.RestoreState != domain.RestoreHeld {
		t.Fatalf("cancelled while unread: %+v", got)
	}
}

// In read-only mode the line lists, without starting them, the backups of VMs and the VMs to be filled, by VM ID and
// how many disks.
func TestLineInReadOnlyModeTellsVMs(t *testing.T) {
	lt := newLineTest(t)
	halted := fakeHalted{}
	lt.line.WatchVMs(halted)
	lt.marked()
	b := lt.readyVMBackup("rov", halted)
	restored := lt.restoreVM("rov-new", b, halted)
	vm, queued := lt.vmBackup("rovq")
	started := len(lt.mover.started)
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable("backup line")
	defer readonly.Disable()
	lt.round()
	if len(lt.mover.started) != started {
		t.Fatalf("started %v", lt.mover.started[started:])
	}
	for _, want := range []string{"virtual machine " + vm.ID + " (2 disks) of project platform into backup " + queued.ID,
		"virtual machine " + restored.VirtualMachine.ID + " (2 disks) of project platform from backup " + b.ID} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q not listed in %q", want, out.String())
		}
	}
}

// A Job the cluster will not even be asked to delete holds the line as one whose pod does not go: ten minutes after
// its work ended the line says it is stuck, though each round ends in that error.
func TestALineWhoseJobCannotBeDeletedSaysItIsStuck(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.backup("rm", lt.volume("rm"))
	lt.round()
	lt.mover.removeErr = errors.New("the cluster does not answer")
	lt.mover.set("backup", b.ID, func(s *kubevirt.MoverState) { s.Done, s.Result = true, manifest })
	if err := lt.line.round(lt.ctx); err == nil {
		t.Fatal("no error from a Job that cannot be deleted")
	}
	if lt.line.Status().Stuck {
		t.Fatal("stuck at once")
	}
	lt.later(11 * time.Minute)
	_ = lt.line.round(lt.ctx)
	if !lt.line.Status().Stuck {
		t.Fatal("not told as stuck ten minutes on")
	}
	lt.mover.removeErr = nil
	lt.round()
	if lt.line.Status().Stuck {
		t.Fatal("still stuck once the Job went")
	}
}

// A line that has started no backup, as after the API started again, tells whether the store is on the disks'
// storage, read-only replicas too: it reads it from the disks' storage class, again a minute later while it cannot,
// and every ten minutes once it can. What it could not read does not hide what it knew.
func TestALineThatStartedNoBackupTellsTheStorage(t *testing.T) {
	for _, replica := range []bool{false, true} {
		lt := newLineTest(t)
		if replica {
			readonly.Enable("backup line")
		}
		lt.round()
		if got := lt.line.Status().Storage; got != kubevirt.StoreStorageUnknown || lt.mover.diskReads != 1 {
			t.Fatalf("replica %v, unreadable: %s after %d reads", replica, got, lt.mover.diskReads)
		}
		lt.round()
		if lt.mover.diskReads != 1 {
			t.Fatalf("replica %v: read again at once", replica)
		}
		lt.mover.disksStorage = kubevirt.StoreSameStorage
		lt.line.storageReadAt = lt.line.storageReadAt.Add(-time.Minute)
		lt.round()
		if got := lt.line.Status().Storage; got != kubevirt.StoreSameStorage {
			t.Fatalf("replica %v: %s, want same", replica, got)
		}
		lt.mover.disksStorage = kubevirt.StoreStorageUnknown
		lt.line.storageReadAt = lt.line.storageReadAt.Add(-time.Minute)
		lt.round()
		if lt.mover.diskReads != 2 {
			t.Fatalf("replica %v: read again within ten minutes of a read that told it", replica)
		}
		lt.line.storageReadAt = lt.line.storageReadAt.Add(-10 * time.Minute)
		lt.round()
		if got := lt.line.Status().Storage; got != kubevirt.StoreSameStorage || lt.mover.diskReads != 3 {
			t.Fatalf("replica %v: %s after %d reads, want same kept", replica, got, lt.mover.diskReads)
		}
		readonly.Disable()
	}
}

// A backup whose disks' storage cannot be read keeps what the line knew of the store.
func TestABackupThatCannotTellTheStorageKeepsWhatWasKnown(t *testing.T) {
	lt := newLineTest(t)
	lt.mover.disksStorage = kubevirt.StoreOtherStorage
	lt.round()
	lt.mover.storage = kubevirt.StoreStorageUnknown
	lt.backup("keep", lt.volume("keep"))
	lt.round()
	if len(lt.mover.started) == 0 {
		t.Fatal("the backup did not start")
	}
	if got := lt.line.Status().Storage; got != kubevirt.StoreOtherStorage {
		t.Fatalf("%s, want other kept", got)
	}
}

// A cluster that takes the connection and does not answer holds a round up for storageReadTimeout only. Why the
// storage cannot be told is logged once, not at every read, and again when it changes.
func TestTheStorageReadEndsAndSaysWhyOnce(t *testing.T) {
	lt := newLineTest(t)
	defer func(was time.Duration) { storageReadTimeout = was }(storageReadTimeout)
	storageReadTimeout = 50 * time.Millisecond
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	lt.mover.disksHang = true
	done := make(chan struct{})
	go func() { lt.round(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the round waited for the storage read")
	}
	lt.line.storageReadAt = lt.line.storageReadAt.Add(-time.Minute)
	lt.round()
	lt.mover.disksHang = false
	lt.line.storageReadAt = lt.line.storageReadAt.Add(-time.Minute)
	lt.round()
	if n := strings.Count(out.String(), "did not answer"); n != 1 {
		t.Errorf("logged %d times: %q", n, out.String())
	}
	if n := strings.Count(out.String(), "not NFS"); n != 1 {
		t.Errorf("a new reason logged %d times: %q", n, out.String())
	}
}

// wantReason sees that a failure the line wrote has the code meant: a change of its words that the codes do not follow
// fails here.
func wantReason(t *testing.T, at int, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("the failure checked at line %d has the code %q, want %q", at, got, want)
	}
}
