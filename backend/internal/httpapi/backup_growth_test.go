package httpapi

import (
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
