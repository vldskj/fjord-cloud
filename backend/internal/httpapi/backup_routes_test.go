package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

type backupEnv struct {
	db     *storepkg.Postgres
	prov   *recordingProvisioner
	states fakeVolumeStates
	snaps  *fakeSnapshotReader
	line   *BackupLine
	router http.Handler
}

func newBackupEnv(t *testing.T, enabled bool) *backupEnv { return newBackupEnvOn(t, enabled, nil) }

// newBackupEnvOn is newBackupEnv with more set in its dependencies by more.
func newBackupEnvOn(t *testing.T, enabled bool, more func(*Dependencies)) *backupEnv {
	db, _ := ownTestDB(t)
	e := &backupEnv{db: db, prov: &recordingProvisioner{}, states: fakeVolumeStates{},
		snaps: &fakeSnapshotReader{states: map[string]kubevirt.SnapshotState{}, halted: map[string]bool{}}}
	// The cluster of these tests has no VPC networking, so a VM made from a backup needs no subnet.
	deps := Dependencies{Version: "test", Store: db, Provisioner: e.prov, VolumeStateReader: e.states, SnapshotStateReader: e.snaps,
		VPCNetworkingUnavailable: true}
	if enabled {
		e.line = NewBackupLine(db, newFakeMover(), e.states, e.prov, 0)
		deps.Backups = &Backups{Store: db, Line: e.line, ReadMiBps: 40}
	}
	if more != nil {
		more(&deps)
	}
	e.router = NewRouterWithDependencies(deps)
	return e
}

func (e *backupEnv) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// known marks the store as checked, with the mark this database keeps.
func (e *backupEnv) known(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.db.AdoptStoreID(ctx, "store-a"); err != nil {
		t.Fatal(err)
	}
	if err := e.db.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: "store-a", FreeBytes: 10, TotalBytes: 100}, ""); err != nil {
		t.Fatal(err)
	}
}

func (e *backupEnv) volume(t *testing.T, name string) domain.Volume {
	t.Helper()
	v, err := e.db.CreateVolume(context.Background(), "platform", domain.CreateVolumeInput{Name: name, SizeGiB: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	return v
}

func data(body map[string]any) map[string]any {
	d, _ := body["data"].(map[string]any)
	return d
}

const projectBase = "/api/v1/projects/platform"

func TestBackupsOff(t *testing.T) {
	e := newBackupEnv(t, false)
	if code, body := e.do(t, http.MethodGet, projectBase+"/backups", ""); code != http.StatusServiceUnavailable || errCode(body) != "BACKUPS_UNAVAILABLE" {
		t.Fatalf("list: %d %v", code, body)
	}
	if _, body := e.do(t, http.MethodGet, "/api/v1/health", ""); body["backups"] != false {
		t.Fatalf("health: %v", body)
	}
}

// A backup is asked for only once the store is known, only of an available volume; it holds the volume until it is
// copied or cancelled.
func TestBackupRoutes(t *testing.T) {
	e := newBackupEnv(t, true)
	if _, body := e.do(t, http.MethodGet, "/api/v1/health", ""); body["backups"] != true {
		t.Fatalf("health: %v", body)
	}
	v := e.volume(t, "data")
	if code, body := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"b1","volumeId":"`+v.ID+`"}`); code != http.StatusServiceUnavailable || errCode(body) != "BACKUP_STORE_UNKNOWN" {
		t.Fatalf("before the store is known: %d %v", code, body)
	}
	e.known(t)
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	if code, body := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"b1","volumeId":"`+v.ID+`"}`); code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" {
		t.Fatalf("volume not available: %d %v", code, body)
	}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	code, body := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"b1","volumeId":"`+v.ID+`"}`)
	if code != http.StatusCreated || data(body)["status"] != domain.BackupQueued || data(body)["sourceId"] != v.ID {
		t.Fatalf("create: %d %v", code, body)
	}
	id := data(body)["id"].(string)
	if code, body := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"b2","volumeId":"`+v.ID+`"}`); code != http.StatusConflict || errCode(body) != "BACKUP_IN_PROGRESS" {
		t.Fatalf("second: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/volumes/"+v.ID, ""); code != http.StatusConflict || errCode(body) != "BACKUP_IN_PROGRESS" {
		t.Fatalf("delete the volume: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, projectBase+"/snapshots", `{"name":"s1","volumeId":"`+v.ID+`"}`); code != http.StatusConflict || errCode(body) != "BACKUP_IN_PROGRESS" {
		t.Fatalf("snapshot of the volume: %d %v", code, body)
	}
	code, body = e.do(t, http.MethodGet, projectBase+"/backups", "")
	list, _ := body["data"].([]any)
	store, _ := body["store"].(map[string]any)
	if code != http.StatusOK || len(list) != 1 || store["known"] != true || store["storage"] != kubevirt.StoreStorageUnknown {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodGet, projectBase+"/backups/"+id, ""); code != http.StatusOK || data(body)["name"] != "b1" {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodGet, "/api/v1/projects/data/backups/"+id, ""); code != http.StatusNotFound || errCode(body) != "BACKUP_NOT_FOUND" {
		t.Fatalf("another project's: %d %v", code, body)
	}
	// Cancelled while waiting, it goes at once, and the volume is free.
	if code, body := e.do(t, http.MethodDelete, projectBase+"/backups/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("cancel: %d %v", code, body)
	}
	if code, _ := e.do(t, http.MethodGet, projectBase+"/backups/"+id, ""); code != http.StatusNotFound {
		t.Fatalf("after cancel: %d", code)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/volumes/"+v.ID, ""); code != http.StatusNoContent {
		t.Fatalf("delete the volume after: %d %v", code, body)
	}
}

// readyBackup makes a backup that the line has copied.
func (e *backupEnv) readyBackup(t *testing.T, name string) domain.Backup {
	t.Helper()
	ctx := context.Background()
	v := e.volume(t, name+"-src")
	b, err := e.db.CreateBackup(ctx, "platform", name, v, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz", SizeBytes: b.SizeBytes}}, ""); err != nil {
		t.Fatal(err)
	}
	b, _ = e.db.GetBackup(ctx, "platform", b.ID)
	return b
}

// A volume made from a backup has its blank disk made at once, and is shown as being restored, unattachable, until the
// line has filled it. Cancelled while it waits, it goes at once.
func TestRestoreRoutes(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	b := e.readyBackup(t, "r")
	code, body := e.do(t, http.MethodPost, projectBase+"/backups/"+b.ID+"/volumes", `{"name":"restored"}`)
	if code != http.StatusCreated || data(body)["restoreState"] != domain.RestoreQueued || data(body)["status"] != volumeRestoring ||
		data(body)["sourceBackupId"] != b.ID {
		t.Fatalf("restore: %d %v", code, body)
	}
	id := data(body)["id"].(string)
	if !slices.Contains(e.prov.volumes.created, id) || data(body)["sizeBytes"] != float64(b.SizeBytes) {
		t.Fatalf("blank disk not made: %+v", e.prov.volumes.created)
	}
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodGet, projectBase+"/volumes/"+id, ""); data(body)["status"] != volumeRestoring {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/backups/"+b.ID, ""); code != http.StatusConflict || errCode(body) != "BACKUP_IN_USE" ||
		!strings.Contains(fmt.Sprint(body), "restored") {
		t.Fatalf("delete the backup: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, projectBase+"/volumes/"+id+"/restore/cancel", ""); code != http.StatusNoContent {
		t.Fatalf("cancel: %d %v", code, body)
	}
	if code, _ := e.do(t, http.MethodGet, projectBase+"/volumes/"+id, ""); code != http.StatusNotFound {
		t.Fatalf("after cancel: %d", code)
	}
	if !slices.Contains(e.prov.volumes.deleted, id) {
		t.Fatal("its disk was not deleted")
	}
	// Only a ready backup makes volumes.
	q, _ := e.db.CreateBackup(context.Background(), "platform", "q", e.volume(t, "q-src"), "admin")
	if code, body := e.do(t, http.MethodPost, projectBase+"/backups/"+q.ID+"/volumes", `{"name":"x"}`); code != http.StatusConflict || errCode(body) != "BACKUP_NOT_READY" {
		t.Fatalf("from a queued backup: %d %v", code, body)
	}
}

// A ready backup is not deleted while the store cannot be read, as it could not be told whether its files went.
func TestBackupDeleteNeedsAKnownStore(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	b := e.readyBackup(t, "k")
	if err := e.db.RecordStoreCheck(context.Background(), storepkg.StoreCheck{}, "the pod did not start"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/backups/"+b.ID, ""); code != http.StatusConflict || errCode(body) != "BACKUP_STORE_UNKNOWN" {
		t.Fatalf("delete: %d %v", code, body)
	}
	e.known(t)
	if code, body := e.do(t, http.MethodDelete, projectBase+"/backups/"+b.ID, ""); code != http.StatusAccepted {
		t.Fatalf("delete with a known store: %d %v", code, body)
	}
	if got, _ := e.db.GetBackup(context.Background(), "platform", b.ID); got.Status != domain.BackupDeleting {
		t.Fatalf("status %s", got.Status)
	}
	// A failed backup may have left files too.
	ctx := context.Background()
	f, err := e.db.CreateBackup(ctx, "platform", "f", e.volume(t, "f-src"), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackupDelete(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: f}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, f.ID, nil, "the mover failed"); err != nil {
		t.Fatal(err)
	}
	if err := e.db.RecordStoreCheck(ctx, storepkg.StoreCheck{}, "the pod did not start"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/backups/"+f.ID, ""); code != http.StatusConflict || errCode(body) != "BACKUP_STORE_UNKNOWN" {
		t.Fatalf("delete a failed backup: %d %v", code, body)
	}
}

// A held volume may hold data it was not made from: it is shown so, cannot be attached, and its owner keeps it as it is
// or deletes it. Cancelling it is not how.
func TestHeldRestoreRoutes(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	b := e.readyBackup(t, "h")
	v, err := e.db.CreateVolumeFromBackup(ctx, "platform", "held", b)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.HoldQueuedRestore(ctx, v.ID, "its disk was found attached"); err != nil {
		t.Fatal(err)
	}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	code, body := e.do(t, http.MethodGet, projectBase+"/volumes/"+v.ID, "")
	// Why it is held is in restoreError, not in its status's message.
	if code != http.StatusOK || data(body)["status"] != volumeHeld || data(body)["restoreState"] != domain.RestoreHeld ||
		!strings.Contains(fmt.Sprint(data(body)["restoreError"]), "found attached") || data(body)["statusMessage"] != nil {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodGet, projectBase+"/volumes", ""); code != http.StatusOK || strings.Contains(fmt.Sprint(body), "statusMessage:its disk") {
		t.Fatalf("list: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, projectBase+"/volumes/"+v.ID+"/restore/cancel", ""); code != http.StatusConflict || errCode(body) != "RESTORE_NOT_RUNNING" {
		t.Fatalf("cancel a held one: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, projectBase+"/volumes/"+v.ID+"/restore/accept", ""); code != http.StatusOK || data(body)["status"] != kubevirt.VolumeAvailable {
		t.Fatalf("keep it: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, projectBase+"/volumes/"+v.ID+"/restore/accept", ""); code != http.StatusConflict {
		t.Fatalf("keep it twice: %d %v", code, body)
	}
	// One held can be deleted like any volume.
	d, _ := e.db.CreateVolumeFromBackup(ctx, "platform", "held-2", b)
	if err := e.db.HoldQueuedRestore(ctx, d.ID, "attached"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/volumes/"+d.ID, ""); code != http.StatusNoContent && code != http.StatusAccepted {
		t.Fatalf("delete a held one: %d %v", code, body)
	}
}

// Admins see the store: how full it is, when it was checked, and whether the line is stuck.
func TestBackupStoreForAdmins(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	code, body := e.do(t, http.MethodGet, "/api/v1/admin/backup-store", "")
	d := data(body)
	if code != http.StatusOK || d["freeBytes"] != float64(10) || d["totalBytes"] != float64(100) || d["known"] != true || d["stuck"] != false ||
		d["readMiBps"] != float64(40) || d["waiting"] != float64(0) {
		t.Fatalf("store: %d %v", code, body)
	}
	if _, err := e.db.CreateBackup(context.Background(), "platform", "w", e.volume(t, "w-src"), "admin"); err != nil {
		t.Fatal(err)
	}
	if _, body := e.do(t, http.MethodGet, "/api/v1/admin/backup-store", ""); data(body)["waiting"] != float64(1) {
		t.Fatalf("one waiting: %v", body)
	}
	// Members are not told these.
	_, body = e.do(t, http.MethodGet, projectBase+"/backups", "")
	if store := body["store"].(map[string]any); store["readMiBps"] != nil || store["waiting"] != nil || store["freeBytes"] != nil {
		t.Fatalf("member view: %v", store)
	}
}

// Before a backup is asked for, the console is told about how long the volume will be held: the copies waiting
// ahead of it and its own, at the read limit, each with a minute to start and stop its pod.
func TestBackupEstimate(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	big := e.volume(t, "big")
	if _, err := e.db.CreateBackup(ctx, "platform", "first", big, "admin"); err != nil {
		t.Fatal(err)
	}
	ready := e.readyBackup(t, "r")
	if _, err := e.db.CreateVolumeFromBackup(ctx, "platform", "restored", ready); err != nil {
		t.Fatal(err)
	}
	v := e.volume(t, "data")
	code, body := e.do(t, http.MethodGet, projectBase+"/volumes/"+v.ID+"/backup-estimate", "")
	// Each 1 GiB at 40 MiB/s is 25.6 s, plus 60 s: the waiting backup ahead, then its own. A restore reads its disk
	// three times: to see it is blank, to fill it, and to check it. What is ahead, 223 s, is given in steps of five
	// minutes; its own copy, 86 s, as it is.
	if code != http.StatusOK || data(body)["seconds"] != float64(300+26+60) {
		t.Fatalf("estimate: %d %v", code, body)
	}
	// Whatever its own size, what is ahead is told in the same step.
	for gib := range 4 {
		own, err := e.db.CreateVolume(ctx, "platform", domain.CreateVolumeInput{Name: fmt.Sprintf("own-%d", gib), SizeGiB: gib + 1})
		if err != nil {
			t.Fatal(err)
		}
		_, body := e.do(t, http.MethodGet, projectBase+"/volumes/"+own.ID+"/backup-estimate", "")
		if ahead := int64(data(body)["seconds"].(float64)) - copySeconds(own.SizeBytes, 40); ahead != 300 {
			t.Fatalf("%d GiB: %v, %d s ahead", gib+1, body, ahead)
		}
	}
	if code, body := e.do(t, http.MethodGet, projectBase+"/volumes/nope/backup-estimate", ""); code != http.StatusNotFound {
		t.Fatalf("unknown volume: %d %v", code, body)
	}
}

// A waiting restore is cancelled, and its volume deleted, only when its disk is not attached: one that is may hold
// data. A held volume attached in the cluster is not deleted either.
func TestRestoreCancelLeavesAttachedDisks(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	b := e.readyBackup(t, "a")
	v, err := e.db.CreateVolumeFromBackup(ctx, "platform", "attached", b)
	if err != nil {
		t.Fatal(err)
	}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	if code, body := e.do(t, http.MethodPost, projectBase+"/volumes/"+v.ID+"/restore/cancel", ""); code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" {
		t.Fatalf("cancel: %d %v", code, body)
	}
	if got, err := e.db.GetVolume(ctx, "platform", v.ID); err != nil || got.RestoreState != domain.RestoreQueued || slices.Contains(e.prov.volumes.deleted, v.ID) {
		t.Fatalf("after: %+v %v", got, err)
	}
	if err := e.db.HoldQueuedRestore(ctx, v.ID, "attached"); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/volumes/"+v.ID, ""); code != http.StatusConflict || errCode(body) != "VOLUME_BUSY" {
		t.Fatalf("delete a held one that is attached: %d %v", code, body)
	}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body := e.do(t, http.MethodDelete, projectBase+"/volumes/"+v.ID, ""); code != http.StatusNoContent && code != http.StatusAccepted {
		t.Fatalf("delete once detached: %d %v", code, body)
	}
}
