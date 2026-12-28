package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// An admin deletes only the record of a backup whose store is lost: never while the store can be read, never one being
// copied; the answer says its files were left where they are.
func TestOnlyTheRecordOfABackupGoesWhileItsStoreIsLost(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	b := lt.readyBackup("rec")
	queued := lt.backup("rec-q", lt.volume("rec-q-v"))

	if code, out := forgetOn(t, lt, b.ID); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("while the store can be read: %d %v", code, out)
	}
	if err := lt.db.RecordStoreCheck(lt.ctx, storepkg.StoreCheck{StoreID: "store-a"}, "the store does not answer"); err != nil {
		t.Fatal(err)
	}
	lt.later(25 * time.Hour)
	if code, out := forgetOn(t, lt, queued.ID); code != http.StatusConflict || errCode(out) != "BACKUP_BEING_COPIED" {
		t.Fatalf("a backup waiting to be copied: %d %v", code, out)
	}
	code, out := forgetOn(t, lt, b.ID)
	if code != http.StatusOK || data(out)["filesDeleted"] != false || data(out)["name"] != b.Name {
		t.Fatalf("with the store lost: %d %v", code, out)
	}
	if _, err := lt.db.GetBackup(lt.ctx, "platform", b.ID); !errors.Is(err, storepkg.ErrBackupNotFound) {
		t.Fatalf("the record is still there: %v", err)
	}
	if code, out := forgetOn(t, lt, b.ID); code != http.StatusNotFound {
		t.Fatalf("again: %d %v", code, out)
	}
}

// A store found to be another one is not known: a backup on it is not deleted, as its files could not be told gone, and
// so it holds its project up; its record alone can go.
func TestABackupOnAStoreSwappedForAnotherIsForgottenNotDeleted(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	b := e.readyBackup(t, "swp")
	if err := e.db.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: "store-b", FreeBytes: 10, TotalBytes: 100}, ""); err != nil {
		t.Fatal(err)
	}
	if code, out := e.do(t, http.MethodDelete, projectBase+"/backups/"+b.ID, ""); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_UNKNOWN" {
		t.Fatalf("delete on another store: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodDelete, "/api/v1/admin/backup-records/platform/"+b.ID, ""); code != http.StatusOK {
		t.Fatalf("forget on another store: %d %v", code, out)
	}
	// The project counts the rows of its backups (projectContents): this one no longer holds it up.
	if _, err := e.db.GetBackup(ctx, "platform", b.ID); !errors.Is(err, storepkg.ErrBackupNotFound) {
		t.Fatalf("the record is still there: %v", err)
	}
}

// forgetOn asks, as an admin, for the record alone of a backup of the line's database.
func forgetOn(t *testing.T, lt *lineTest, id string) (int, map[string]any) {
	t.Helper()
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: lt.db, Provisioner: lt.prov, VolumeStateReader: lt.states,
		Backups: &Backups{Store: lt.db, Line: lt.line, ReadMiBps: 40}, VPCNetworkingUnavailable: true})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/backup-records/platform/"+id, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// A store whose server died can hang the line: its pod does not go, no check starts, and the last check that read the
// store stays the last one. A day after it, the store counts as lost and a backup's record alone can go; the work the
// line hangs on still cannot.
func TestARecordGoesADayAfterTheStoreWasLastReadThoughTheLineHangs(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	ready := lt.readyBackup("lost")
	busy := lt.backup("hang", lt.volume("hang"))
	lt.round()
	if err := lt.db.MarkBackupDeleting(lt.ctx, "platform", busy.ID); err != nil {
		t.Fatal(err)
	}
	lt.mover.stuck[kubevirt.MoverJobName("backup", busy.ID)] = true
	lt.round()
	lt.later(11 * time.Minute)
	lt.round()
	if !lt.line.Status().Stuck {
		t.Fatal("the line does not hang")
	}
	code, out := forgetOn(t, lt, ready.ID)
	if code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("with the store read minutes ago: %d %v", code, out)
	}
	if msg, _ := out["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "24 hours") {
		t.Fatalf("the answer does not say from when: %q", msg)
	}
	lt.later(23 * time.Hour)
	lt.round()
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("before a day: %d %v", code, out)
	}
	lt.later(2 * time.Hour)
	lt.round()
	if !lt.line.Status().Stuck {
		t.Fatal("the line no longer hangs")
	}
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusOK {
		t.Fatalf("a day after the store was last read, the line hanging: %d %v", code, out)
	}
	if code, out := forgetOn(t, lt, busy.ID); code != http.StatusConflict {
		t.Fatalf("the backup the line hangs on: %d %v", code, out)
	}
}

// A check that failed once, as when the mover's pod could not start, does not make the store lost: its records stay
// until no check has read it for a day.
func TestOneFailedCheckDoesNotLetARecordGo(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	ready := lt.readyBackup("once")
	if err := lt.db.RecordStoreCheck(lt.ctx, storepkg.StoreCheck{}, "the mover's pod did not start in 10 minutes"); err != nil {
		t.Fatal(err)
	}
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("after one failed check: %d %v", code, out)
	}
	lt.later(25 * time.Hour)
	if err := lt.db.RecordStoreCheck(lt.ctx, storepkg.StoreCheck{}, "the store does not answer"); err != nil {
		t.Fatal(err)
	}
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusOK {
		t.Fatalf("with no check reading the store for a day: %d %v", code, out)
	}
}

// A store not read for a day is not lost when nothing says it is: the last check went well and the line does not
// hang, as right after the API was off for a day, after an old database was put back, or while one long copy holds the
// checks off. Its records stay until a check fails or the line hangs.
func TestADayWithoutACheckIsNotAStoreLost(t *testing.T) {
	lt := newLineTest(t)
	lt.marked()
	ready := lt.readyBackup("late")
	lt.later(25 * time.Hour)
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("a day after a check that went well, the line not hanging: %d %v", code, out)
	}
	if err := lt.db.RecordStoreCheck(lt.ctx, storepkg.StoreCheck{}, "the store does not answer"); err != nil {
		t.Fatal(err)
	}
	if code, out := forgetOn(t, lt, ready.ID); code != http.StatusOK {
		t.Fatalf("then a check failed: %d %v", code, out)
	}
}
