package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// An admin deletes only the record of a backup whose store is lost: never while the store can be read, never one being
// copied; the answer says its files were left where they are.
func TestOnlyTheRecordOfABackupGoesWhileItsStoreIsLost(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	b := e.readyBackup(t, "rec")
	queued, err := e.db.CreateBackup(ctx, "platform", "rec-q", e.volume(t, "rec-q-v"), "admin")
	if err != nil {
		t.Fatal(err)
	}
	forget := func(id string) (int, map[string]any) {
		return e.do(t, http.MethodDelete, "/api/v1/admin/backup-records/platform/"+id, "")
	}

	if code, out := forget(b.ID); code != http.StatusConflict || errCode(out) != "BACKUP_STORE_READABLE" {
		t.Fatalf("while the store can be read: %d %v", code, out)
	}
	if err := e.db.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: "store-a"}, "the store does not answer"); err != nil {
		t.Fatal(err)
	}
	if code, out := forget(queued.ID); code != http.StatusConflict || errCode(out) != "BACKUP_BEING_COPIED" {
		t.Fatalf("a backup waiting to be copied: %d %v", code, out)
	}
	code, out := forget(b.ID)
	if code != http.StatusOK || data(out)["filesDeleted"] != false || data(out)["name"] != b.Name {
		t.Fatalf("with the store lost: %d %v", code, out)
	}
	if _, err := e.db.GetBackup(ctx, "platform", b.ID); !errors.Is(err, storepkg.ErrBackupNotFound) {
		t.Fatalf("the record is still there: %v", err)
	}
	if code, out := forget(b.ID); code != http.StatusNotFound {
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
