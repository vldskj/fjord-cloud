package httpapi

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// A disk that still grows is not backed up, as the copy would not be the size the backup records; and a disk that a
// backup waits to read, or reads, does not grow.
func TestBackupsAndGrowingDisksWaitForEachOther(t *testing.T) {
	status := fakeStatusReader{statuses: map[string]string{}, details: map[string]domain.VirtualMachineDetail{}}
	e := newBackupEnvOn(t, true, func(d *Dependencies) { d.StatusReader, d.VolumeGrowth = status, fakeGrowth(true) })
	e.known(t)
	vm, v := e.vm(t, "vgw")
	free := e.volume(t, "vgw-free")
	e.snaps.halted[vm.ID] = true
	status.details[vm.ID] = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded"}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	post := func(body string) (int, map[string]any) { return e.do(t, http.MethodPost, projectBase+"/backups", body) }
	want := func(what string, code int, out map[string]any, status int, errorCode string) {
		t.Helper()
		if code != status || errorCode != "" && errCode(out) != errorCode {
			t.Errorf("%s: %d %v, want %d %s", what, code, out, status, errorCode)
		}
	}

	e.states[free.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, Growing: true}
	code, out := post(`{"name":"g1","volumeId":"` + free.ID + `"}`)
	want("a growing volume", code, out, http.StatusConflict, "VOLUME_GROWING")
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse, Growing: true}
	code, out = post(`{"name":"g2","vmId":"` + vm.ID + `"}`)
	want("a VM with a growing volume", code, out, http.StatusConflict, "VM_DISK_GROWING")
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	status.details[vm.ID] = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded", RootDiskGrowing: true}
	code, out = post(`{"name":"g3","vmId":"` + vm.ID + `"}`)
	want("a VM with a growing root disk", code, out, http.StatusConflict, "VM_DISK_GROWING")

	status.details[vm.ID] = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded"}
	e.states[free.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	code, out = post(`{"name":"g4","vmId":"` + vm.ID + `"}`)
	want("the VM once grown", code, out, http.StatusCreated, "")
	code, out = post(`{"name":"g5","volumeId":"` + free.ID + `"}`)
	want("the volume once grown", code, out, http.StatusCreated, "")

	code, out = e.do(t, http.MethodPost, projectBase+"/vms/"+vm.ID+"/grow-root-disk", `{"sizeGiB":100}`)
	want("the root disk of a VM backed up", code, out, http.StatusConflict, "BACKUP_IN_PROGRESS")
	code, out = e.do(t, http.MethodPost, projectBase+"/volumes/"+v.ID+"/grow", `{"sizeGiB":100}`)
	want("a volume of a VM backed up", code, out, http.StatusConflict, "BACKUP_IN_PROGRESS")
	code, out = e.do(t, http.MethodPost, projectBase+"/volumes/"+free.ID+"/grow", `{"sizeGiB":100}`)
	want("a volume backed up", code, out, http.StatusConflict, "BACKUP_IN_PROGRESS")
	if len(e.prov.grownRoots) != 0 {
		t.Errorf("the cluster was asked to grow %v", e.prov.grownRoots)
	}
}

// A volume's backup waits to know whether its disk grows: where disks grow, a size not read refuses it with 503.
// Where they do not, nothing is held up.
func TestAVolumesBackupWaitsToKnowWhetherItGrows(t *testing.T) {
	for _, grows := range []bool{true, false} {
		e := newBackupEnvOn(t, true, func(d *Dependencies) { d.VolumeGrowth = fakeGrowth(grows) })
		e.known(t)
		v := e.volume(t, fmt.Sprintf("vgu-%t", grows))
		e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, GrowthUnread: true}
		code, out := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"u","volumeId":"`+v.ID+`"}`)
		if grows && (code != http.StatusServiceUnavailable || errCode(out) != "VOLUME_STATE_UNAVAILABLE") {
			t.Errorf("a volume whose size was not read, where disks grow: %d %v", code, out)
		}
		if !grows && code != http.StatusCreated {
			t.Errorf("a volume whose size was not read, where disks do not grow: %d %v", code, out)
		}
	}
}

// A grow the cluster stopped with an error does not hold a backup up: the backup records the size asked for, at least
// the disk's, so a disk made from it is never smaller than the one backed up. One still growing waits, as before.
func TestABackupTakesADiskWhoseGrowStoppedOnAnError(t *testing.T) {
	status := fakeStatusReader{statuses: map[string]string{}, details: map[string]domain.VirtualMachineDetail{}}
	e := newBackupEnvOn(t, true, func(d *Dependencies) { d.StatusReader, d.VolumeGrowth = status, fakeGrowth(true) })
	e.known(t)
	vm, v := e.vm(t, "vgs")
	free := e.volume(t, "vgs-free")
	e.snaps.halted[vm.ID] = true
	if _, err := e.db.GrowVolume(t.Context(), "platform", free.ID, free.SizeBytes+1<<30); err != nil {
		t.Fatal(err)
	}
	stopped := "Ensuring the volume is large enough failed: no space left"
	e.states[free.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, Growing: true, GrowMessage: stopped}
	code, out := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"s1","volumeId":"`+free.ID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("a volume whose grow stopped: %d %v", code, out)
	}
	if got := int64(data(out)["sizeBytes"].(float64)); got != free.SizeBytes+1<<30 {
		t.Errorf("the backup records %d bytes, not the %d asked for", got, free.SizeBytes+1<<30)
	}

	status.details[vm.ID] = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded", RootDiskGrowing: true, RootDiskGrowMessage: stopped}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse, Growing: true, GrowMessage: stopped}
	if code, out := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"s2","vmId":"`+vm.ID+`"}`); code != http.StatusCreated {
		t.Fatalf("a VM whose grows stopped: %d %v", code, out)
	}
}

// A VM's backup waits, as a volume's does, to know whether its volumes grow.
func TestAVMsBackupWaitsToKnowWhetherItsVolumesGrow(t *testing.T) {
	status := fakeStatusReader{statuses: map[string]string{}, details: map[string]domain.VirtualMachineDetail{}}
	e := newBackupEnvOn(t, true, func(d *Dependencies) { d.StatusReader, d.VolumeGrowth = status, fakeGrowth(true) })
	e.known(t)
	vm, v := e.vm(t, "vgv")
	e.snaps.halted[vm.ID] = true
	status.details[vm.ID] = domain.VirtualMachineDetail{DataVolumePhase: "Succeeded"}
	e.states[v.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse, GrowthUnread: true}
	code, out := e.do(t, http.MethodPost, projectBase+"/backups", `{"name":"u","vmId":"`+vm.ID+`"}`)
	if code != http.StatusServiceUnavailable || errCode(out) != "VM_STATUS_UNAVAILABLE" {
		t.Fatalf("a VM whose volume's size was not read: %d %v", code, out)
	}
}
