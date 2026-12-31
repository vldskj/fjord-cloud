package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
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

// A volume whose restore failed or is held says so in its status, and its restore's words are in restoreError only:
// somebody who is no admin gets neither, only the code.
func TestAVolumesStatusDoesNotCarryItsRestoresWords(t *testing.T) {
	words := "the backup's files could not be read from the store: open /store/manifest.json: stale NFS file handle"
	for state, wantStatus := range map[string]string{domain.RestoreFailed: "Failed", domain.RestoreHeld: volumeHeld} {
		volumes := applyVolumeStates([]domain.Volume{{ID: "v", RestoreState: state, RestoreError: words, RestoreReason: "STORE_UNREADABLE"}}, nil)
		rec := httptest.NewRecorder()
		writeJSON(&memberWriter{ResponseWriter: rec}, http.StatusOK, map[string]any{"data": volumes[0]})
		var got struct{ Data map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Data["status"] != wantStatus || got.Data["restoreError"] != "STORE_UNREADABLE" {
			t.Errorf("%s: %v", state, got.Data)
		}
		if message, _ := got.Data["statusMessage"].(string); strings.Contains(message, "store") {
			t.Errorf("%s: statusMessage %q has the restore's words", state, message)
		}
	}
}

// A held volume whose disk the cluster has in use keeps what the cluster says of it, as the screens read from it on
// which VM it still is.
func TestAHeldVolumeInUseKeepsTheClustersWords(t *testing.T) {
	said := "virtual machine platform-vm-1 still has it attached"
	volumes := applyVolumeStates([]domain.Volume{{ID: "v", RestoreState: domain.RestoreHeld, RestoreError: "its disk was found attached",
		RestoreReason: "DISK_ATTACHED"}}, map[string]kubevirt.VolumeState{"v": {Status: "Detaching", Message: said}})
	if volumes[0].Status != "Detaching" || volumes[0].StatusMessage != said {
		t.Fatalf("%+v", volumes[0])
	}
}

// An image's and a snapshot's failure, and a revert's, reach somebody who is no admin as their codes too; an admin
// gets the words.
func TestMembersGetImageSnapshotAndRevertCodes(t *testing.T) {
	sent := "Unable to connect to http data source: expected status code 200, got 404. Status: 404 Not Found"
	value := map[string]any{"data": map[string]any{
		"image":    domain.Image{ID: "i", Status: "Failed", StatusMessage: sent, StatusReason: "IMAGE_URL_NOT_FOUND"},
		"snapshot": domain.Snapshot{ID: "s", StatusMessage: "failed to create archive for snapshot: exit status 1: tar: /x", StatusReason: "SNAPSHOT_COPY_FAILED"},
		"volume":   domain.Volume{ID: "v", RevertError: "Claim Lost", RevertReason: "REVERT_DISK_LOST"},
		"vm":       domain.VirtualMachine{ID: "m", RevertError: "the cluster could not make the new disk", RevertReason: "REVERT_NOT_MADE"},
	}}
	for _, admin := range []bool{false, true} {
		rec := httptest.NewRecorder()
		var w http.ResponseWriter = rec
		if !admin {
			w = &memberWriter{ResponseWriter: rec}
		}
		writeJSON(w, http.StatusOK, value)
		var got struct{ Data map[string]map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for what, want := range map[string][3]string{
			"image statusMessage":    {got.Data["image"]["statusMessage"].(string), "IMAGE_URL_NOT_FOUND", sent},
			"snapshot statusMessage": {got.Data["snapshot"]["statusMessage"].(string), "SNAPSHOT_COPY_FAILED", "failed to create archive"},
			"volume revertError":     {got.Data["volume"]["revertError"].(string), "REVERT_DISK_LOST", "Claim Lost"},
			"vm revertError":         {got.Data["vm"]["revertError"].(string), "REVERT_NOT_MADE", "the cluster could not make"},
		} {
			if !admin && want[0] != want[1] {
				t.Errorf("member's %s: %q, want %q", what, want[0], want[1])
			}
			if admin && !strings.HasPrefix(want[0], want[2]) {
				t.Errorf("admin's %s: %q, want the words", what, want[0])
			}
		}
	}
}

// A snapshot's code is read from what the cluster says of it, where its status is filled in.
func TestASnapshotsReasonComesWithItsStatus(t *testing.T) {
	reader := &fakeSnapshotReader{states: map[string]kubevirt.SnapshotState{
		"s1": {Status: kubevirt.SnapshotFailed, Message: "VolumeSnapshotContent is missing"},
		"s2": {Status: kubevirt.SnapshotReady},
	}}
	ready := time.Now()
	got := withSnapshotState(t.Context(), t.Context(), nil, reader, []domain.Snapshot{{ID: "s1"}, {ID: "s2", ReadyAt: &ready}})
	if got[0].StatusReason != "SNAPSHOT_RECORD_LOST" || got[1].StatusReason != "" {
		t.Errorf("reasons %q, %q; want SNAPSHOT_RECORD_LOST and none", got[0].StatusReason, got[1].StatusReason)
	}
}
