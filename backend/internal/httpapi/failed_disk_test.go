package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

func TestAVMWithAFailedDiskIsNotTurnedOnOrOff(t *testing.T) {
	const vm = "/api/v1/projects/mine/vms/mine-web"
	diskOf := func(volumeID string) string {
		spec := map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{}}}}}}
		kubevirt.AttachVolumeToSpec(spec, domain.Volume{ID: volumeID})
		return spec["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["volumes"].([]any)[0].(map[string]any)["name"].(string)
	}
	for name, c := range map[string]struct {
		disk       *domain.FailedDisk
		err        error
		code, name string
		running    string // the code while it runs, when it is another one
	}{
		"none":            {},
		"a volume":        {disk: &domain.FailedDisk{Kind: domain.DiskVolume, Disk: diskOf("mine-v")}, code: "VM_DISK_FAILED", name: "data"},
		"one not known":   {disk: &domain.FailedDisk{Kind: domain.DiskVolume, Disk: "vol-x"}, code: "VM_DISK_FAILED", name: "vol-x"},
		"the root disk":   {disk: &domain.FailedDisk{Kind: domain.DiskRoot, Disk: "rootdisk"}, code: "VM_ROOT_DISK_FAILED"},
		"the drive":       {disk: &domain.FailedDisk{Kind: domain.DiskMedia, Disk: "cdrom-media"}, code: "VM_CDROM_FAILED"},
		"the install ISO": {disk: &domain.FailedDisk{Kind: domain.DiskInstallISO, Disk: "cdrom-0"}, code: "VM_CDROM_FAILED", running: "VM_INSTALL_CDROM_FAILED_RUNNING"},
		"not read":        {err: errors.New("no answer")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixtureWith(t, fakeStatusReader{statuses: map[string]string{"mine-web": "Running"}, failedDisk: c.disk, diskErr: c.err}, moveHost("kvm2", "", 4<<30))
			for _, request := range []struct {
				path, body, when string
				off              bool // it turns the VM off
			}{{vm + "/start", "", "", false}, {vm + "/restart", "", "_RUNNING", true}, {movePath, `{"restart":true}`, "_RUNNING", true}} {
				status, code := http.StatusAccepted, ""
				if c.code != "" {
					status, code = http.StatusConflict, c.code+request.when
					if request.off && c.running != "" {
						code = c.running
					}
				} else if c.err != nil && request.off {
					status, code = http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE"
				}
				w := f.send("root", "POST", request.path, request.body)
				var answer struct{ Error struct{ Code, Name string } }
				_ = json.Unmarshal(w.Body.Bytes(), &answer)
				if w.Code != status || answer.Error.Code != code || answer.Error.Name != c.name {
					t.Errorf("%s: %d %s", request.path, w.Code, w.Body)
				}
			}
			refused := c.code != ""
			if (len(f.provisioner.startedVMs) == 0) != refused || (len(f.provisioner.restartedVMs) == 0) != (refused || c.err != nil) || (f.moves.move.State == "") != (refused || c.err != nil) {
				t.Errorf("started %v, restarted %v, moved %+v", f.provisioner.startedVMs, f.provisioner.restartedVMs, f.moves.move)
			}
		})
	}
	// It goes on running where it is moved while it runs.
	f := newMoveFixtureWith(t, fakeStatusReader{statuses: map[string]string{"mine-web": "Running"}, failedDisk: &domain.FailedDisk{Kind: domain.DiskVolume}}, moveHost("kvm2", "", 4<<30))
	if w := f.send("root", "POST", movePath, `{}`); w.Code != http.StatusAccepted {
		t.Errorf("moved while it runs: %d %s", w.Code, w.Body)
	}
}
