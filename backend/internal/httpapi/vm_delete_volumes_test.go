package httpapi

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// available says the volumes are free in the cluster.
func available(ids ...string) fakeVolumeStates {
	states := fakeVolumeStates{}
	for _, id := range ids {
		states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	}
	return states
}

func (s *fakeCatalogStore) KeepVolumeFromVMDelete(_ context.Context, _, id string) error {
	delete(s.goingWithVM, id)
	return nil
}

func (s *fakeCatalogStore) ListVolumesGoingWithVM(_ context.Context, projectID, vmID string) ([]domain.Volume, error) {
	out := []domain.Volume{}
	deleting := slices.ContainsFunc(s.vms, func(vm domain.VirtualMachine) bool {
		return vm.ID == vmID && vm.Status == domain.VirtualMachineDeleting
	})
	for _, v := range s.volumes {
		if deleting && v.ProjectID == projectID && v.VMID == vmID && s.goingWithVM[v.ID] == vmID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) DeleteVolumeWithVM(_ context.Context, projectID, id, vmID string, clusterDelete func(domain.Volume) error) error {
	i := s.findVolume(projectID, id)
	if i < 0 {
		return storepkg.ErrVolumeNotFound
	}
	if s.volumes[i].VMID != "" && (s.volumes[i].VMID != vmID || s.goingWithVM[id] != vmID) {
		return storepkg.ErrVolumeAttached
	}
	if err := clusterDelete(s.volumes[i]); err != nil {
		return err
	}
	s.volumes = append(s.volumes[:i], s.volumes[i+1:]...)
	return nil
}

func volumeIDs(vs []domain.Volume) []string {
	out := []string{}
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}

// The delete takes the volumes the person saw and checked, once the cluster has let the VM go; one attached after
// they looked stays.
func TestDeleteVMTakesTheVolumesAskedFor(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.store.volumes = []domain.Volume{
		{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web"},
		{ID: "platform-logs", ProjectID: "platform", Name: "logs", VMID: "platform-web"},
		{ID: "platform-late", ProjectID: "platform", Name: "late", VMID: "platform-web"},
	}
	held := map[string]bool{"platform-web": true}
	f.deps.StatusReader = fakeStatusReader{held: held}
	f.deps.VolumeStateReader = available("platform-data", "platform-logs", "platform-late")
	var loop *VMDeleteSync
	f.router, _, f.sync, _, _, loop, _, _, _ = NewRouterWithSyncs(f.deps)

	if rec := f.do("DELETE", "/vms/platform-web?volumes=platform-data,platform-logs", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(f.vms.volumes.deleted) != 0 {
		t.Fatalf("volumes deleted while the VM is held: %v", f.vms.volumes.deleted)
	}
	held["platform-web"] = false
	loop.round(context.Background())
	loop.settle()
	if len(f.store.vms) != 0 {
		t.Fatalf("VM not gone: %+v", f.store.vms)
	}
	if !slices.Equal(f.vms.volumes.deleted, []string{"platform-data", "platform-logs"}) {
		t.Fatalf("cluster deletes: %v", f.vms.volumes.deleted)
	}
	if got := volumeIDs(f.store.volumes); !slices.Equal(got, []string{"platform-late"}) || f.store.volumes[0].VMID != "" {
		t.Fatalf("left volumes: %+v", f.store.volumes)
	}
}

// A volume the person saw that is no longer on the VM, or another VM's, stops the delete: what they checked changed.
func TestDeleteVMRefusesVolumesNotOnIt(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}, {ID: "platform-db", ProjectID: "platform", Name: "db", SubnetID: "a"}}
	f.store.volumes = []domain.Volume{
		{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web"},
		{ID: "platform-other", ProjectID: "platform", Name: "other", VMID: "platform-db"},
		{ID: "platform-free", ProjectID: "platform", Name: "free"},
	}
	f.restart()
	for _, ids := range []string{"platform-data,platform-other", "platform-free", "platform-nothing"} {
		rec := f.do("DELETE", "/vms/platform-web?volumes="+ids, "")
		if rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_VOLUMES_CHANGED" {
			t.Fatalf("%s: %d %s", ids, rec.Code, rec.Body)
		}
	}
	if len(f.vms.deletedVMs) != 0 || f.store.vms[0].Status == domain.VirtualMachineDeleting {
		t.Fatalf("VM deleted after a refusal: %v %+v", f.vms.deletedVMs, f.store.vms)
	}
}

// A volume being reverted keeps the VM: it would not be deleted with it.
func TestDeleteVMRefusesARevertingVolume(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web", RevertingTo: "platform-snap"}}
	f.restart()
	rec := f.do("DELETE", "/vms/platform-web?volumes=platform-data", "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "VOLUME_REVERTING" {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(f.vms.deletedVMs) != 0 {
		t.Fatalf("VM deleted: %v", f.vms.deletedVMs)
	}
}

// A volume whose cluster delete fails keeps the VM Deleting, so the loop tries again.
func TestVMWaitsForTheVolumesGoingWithIt(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web"}}
	held := map[string]bool{"platform-web": true}
	f.deps.StatusReader = fakeStatusReader{held: held}
	f.deps.VolumeStateReader = available("platform-data")
	var loop *VMDeleteSync
	f.router, _, f.sync, _, _, loop, _, _, _ = NewRouterWithSyncs(f.deps)
	if rec := f.do("DELETE", "/vms/platform-web?volumes=platform-data", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	held["platform-web"] = false
	f.vms.deleteErr = context.DeadlineExceeded
	loop.round(context.Background())
	loop.settle()
	if len(f.store.vms) != 1 || len(f.store.volumes) != 1 {
		t.Fatalf("VM or volume gone though the volume's delete failed: %+v %+v", f.store.vms, f.store.volumes)
	}
}

// The log says which volumes went with the VM, by name.
func TestAuditSaysTheVolumesGoingWithAVM(t *testing.T) {
	store := &fakeCatalogStore{
		vms:     []domain.VirtualMachine{{ID: "mine-web", ProjectID: "mine", Name: "web"}},
		volumes: []domain.Volume{{ID: "mine-data", ProjectID: "mine", Name: "data", VMID: "mine-web"}, {ID: "mine-logs", ProjectID: "mine", Name: "logs", VMID: "mine-web"}},
	}
	a, audit := newAuditTest(t, NewRouter("test", store))
	a.send("member", "DELETE", "/api/v1/projects/mine/vms/mine-web?volumes=mine-data,mine-logs", "")
	if got := audit.take(); len(got) != 1 || got[0].Detail != "volumes:data,logs" {
		t.Fatalf("audit: %+v", got)
	}
}

// A volume the cluster says another VM still has is not deleted: the database may not know that VM, as after a restored
// backup. It stays without its mark and the VM's delete ends; one whose state cannot be read keeps the VM Deleting.
func TestVMDeleteLeavesAVolumeAnotherVMHas(t *testing.T) {
	for _, unreadable := range []bool{false, true} {
		f := newDNSFixture("a")
		f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
		f.store.volumes = []domain.Volume{
			{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web"},
			{ID: "platform-shared", ProjectID: "platform", Name: "shared", VMID: "platform-web"},
		}
		held := map[string]bool{"platform-web": true}
		f.deps.StatusReader = fakeStatusReader{held: held}
		states := available("platform-data")
		states["platform-shared"] = kubevirt.VolumeState{Status: kubevirt.VolumeDetaching, Message: "virtual machine platform-db still uses it"}
		if unreadable {
			states[unreadableStates] = kubevirt.VolumeState{}
		}
		f.deps.VolumeStateReader = states
		var loop *VMDeleteSync
		f.router, _, f.sync, _, _, loop, _, _, _ = NewRouterWithSyncs(f.deps)
		if rec := f.do("DELETE", "/vms/platform-web?volumes=platform-data,platform-shared", ""); rec.Code != http.StatusAccepted {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body)
		}
		held["platform-web"] = false
		loop.round(context.Background())
		loop.settle()
		if unreadable {
			if len(f.store.vms) != 1 || len(f.store.volumes) != 2 || len(f.vms.volumes.deleted) != 0 {
				t.Fatalf("unreadable: deleted without reading the cluster: %+v %+v %v", f.store.vms, f.store.volumes, f.vms.volumes.deleted)
			}
			continue
		}
		if len(f.store.vms) != 0 || !slices.Equal(f.vms.volumes.deleted, []string{"platform-data"}) {
			t.Fatalf("VM %+v, cluster deletes %v", f.store.vms, f.vms.volumes.deleted)
		}
		if got := volumeIDs(f.store.volumes); !slices.Equal(got, []string{"platform-shared"}) || f.store.goingWithVM["platform-shared"] != "" {
			t.Fatalf("left volumes %+v, marks %v", f.store.volumes, f.store.goingWithVM)
		}
	}
}

// A delete that fails leaves no mark: a later delete that does not ask for the volume does not take it.
func TestFailedVMDeleteLeavesNoMark(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", VMID: "platform-web"}}
	f.deps.VolumeStateReader = available("platform-data")
	f.vms.deleteVMErr = context.DeadlineExceeded
	f.restart()
	if rec := f.do("DELETE", "/vms/platform-web?volumes=platform-data", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(f.store.goingWithVM) != 0 {
		t.Fatalf("marks after a failed delete: %v", f.store.goingWithVM)
	}
}

// A volume on a VM being deleted takes no new snapshot: its VM's delete may take it, and waits for snapshots of it.
func TestSnapshotRefusesVolumeOfAVMBeingDeleted(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	if code, body := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach: %d %v", code, body)
	}
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	e.snaps.halted["platform-web-01"] = true
	e.store.vms[e.store.findVM("platform", "platform-web-01")].Status = domain.VirtualMachineDeleting
	code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`)
	if code != http.StatusConflict || errCode(body) != "VM_DELETING" {
		t.Fatalf("VM being deleted: %d %v", code, body)
	}
	if len(e.store.snapshots) != 0 {
		t.Fatalf("snapshots %v", e.store.snapshots)
	}
}
