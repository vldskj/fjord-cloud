package httpapi

import (
	"context"
	"net/http"
	"testing"

	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// Only an admin deletes a backup's record alone, only as one of its own project, and the log still says which backup it
// was after the record is gone.
func TestWhoDeletedTheRecordOfABackupIsLogged(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := context.Background()
	b := e.readyBackup(t, "aud")
	if err := e.db.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: "store-b", FreeBytes: 10, TotalBytes: 100}, ""); err != nil {
		t.Fatal(err)
	}
	a, audit := newAuditTest(t, e.router)
	for _, c := range []struct {
		user, project string
		status        int
		name, detail  string
	}{
		{"member", "platform", http.StatusForbidden, "", ""},
		{"root", "data", http.StatusNotFound, "", ""},
		{"root", "platform", http.StatusOK, b.Name, "record-only files-left-on-store"},
	} {
		if _, err := e.db.GetBackup(ctx, "platform", b.ID); err != nil {
			t.Fatalf("before %s in %s: %v", c.user, c.project, err)
		}
		w := a.send(c.user, http.MethodDelete, "/api/v1/admin/backup-records/"+c.project+"/"+b.ID, "")
		got := audit.take()
		if w.Code != c.status || len(got) != 1 || got[0].UserID != c.user || got[0].ProjectID != c.project || got[0].TargetName != c.name ||
			got[0].Detail != c.detail || got[0].Status != c.status {
			t.Errorf("%s in %s: %d %s, logged %+v", c.user, c.project, w.Code, w.Body, got)
		}
	}
}
