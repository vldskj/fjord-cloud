package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Somebody who is no admin gets a failure's code where its words were, for backups and restores; an admin gets the
// words. A volume's own status message is not a restore's, and stays.
func TestMembersGetOnlyReasonCodes(t *testing.T) {
	value := map[string]any{"data": map[string]any{
		"backup": domain.Backup{ID: "b", StatusMessage: "the mover failed: open /srv/fjord/x", StatusReason: "MOVER_FAILED"},
		"volume": domain.Volume{ID: "v", StatusMessage: "virtual machine vm-1 still has it", RestoreError: "its copy went away before it ended",
			RestoreReason: "JOB_GONE"},
		"vm": domain.VirtualMachine{ID: "m", RestoreError: "its root disk (disk 0) is Failed", RestoreReason: "DISK_NOT_READY"},
	}}
	read := func(w http.ResponseWriter, rec *httptest.ResponseRecorder) map[string]map[string]any {
		writeJSON(w, http.StatusOK, value)
		var got struct{ Data map[string]map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.Data
	}
	rec := httptest.NewRecorder()
	member := read(&memberWriter{ResponseWriter: rec}, rec)
	for what, want := range map[string][2]string{
		"backup statusMessage": {member["backup"]["statusMessage"].(string), "MOVER_FAILED"},
		"volume restoreError":  {member["volume"]["restoreError"].(string), "JOB_GONE"},
		"vm restoreError":      {member["vm"]["restoreError"].(string), "DISK_NOT_READY"},
		"volume statusMessage": {member["volume"]["statusMessage"].(string), "virtual machine vm-1 still has it"},
	} {
		if want[0] != want[1] {
			t.Errorf("member's %s: %q, want %q", what, want[0], want[1])
		}
	}
	rec = httptest.NewRecorder()
	admin := read(rec, rec)
	if got := admin["backup"]["statusMessage"]; got != "the mover failed: open /srv/fjord/x" {
		t.Errorf("admin's backup statusMessage: %q", got)
	}
	if got := admin["vm"]["restoreError"]; got != "its root disk (disk 0) is Failed" {
		t.Errorf("admin's vm restoreError: %q", got)
	}
}
