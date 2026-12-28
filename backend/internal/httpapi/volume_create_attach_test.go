package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// A volume made to be attached is not made when the VM cannot take it: the VM is backed up or being deleted. One the
// VM stops taking while it is made is kept, detached, and the answer says so.
func TestANewVolumeForAVMIsMadeOnlyWhenTheVMTakesIt(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := t.Context()
	vm, _ := e.vm(t, "nva")
	create := func(name string) (int, map[string]any) {
		return e.do(t, http.MethodPost, projectBase+"/volumes", `{"name":"`+name+`","sizeGiB":1,"vmId":"`+vm.ID+`"}`)
	}
	made := func() int { return len(e.prov.volumes.created) }

	b, err := e.db.CreateVMBackup(ctx, "platform", "nva-b", vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if code, out := create("nva-1"); code != http.StatusConflict || errCode(out) != "BACKUP_IN_PROGRESS" || made() != 0 {
		t.Fatalf("for a VM backed up: %d %v, %d made", code, out, made())
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, b.ID, nil, "failed for the test"); err != nil {
		t.Fatal(err)
	}

	// The VM is backed up while the volume is made: the volume stays, detached.
	var meanwhile domain.Backup
	e.prov.onCreate = func() {
		e.prov.onCreate = nil
		if meanwhile, err = e.db.CreateVMBackup(ctx, "platform", "nva-b2", vm.ID, "admin"); err != nil {
			t.Error(err)
		}
	}
	code, out := create("nva-2")
	if code != http.StatusConflict || errCode(out) != "VOLUME_CREATED_NOT_ATTACHED" || !strings.Contains(out["error"].(map[string]any)["message"].(string), "nva-b2") {
		t.Fatalf("a VM backed up meanwhile: %d %v", code, out)
	}
	list, err := e.db.ListVolumes(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, v := range list {
		kept = kept || v.Name == "nva-2" && v.VMID == ""
	}
	if !kept || len(e.prov.volumes.deleted) != 0 {
		t.Fatalf("the volume made is not kept detached: %+v, deleted %v", list, e.prov.volumes.deleted)
	}
	// A VM being deleted takes none.
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: meanwhile}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, meanwhile.ID, nil, "failed for the test"); err != nil {
		t.Fatal(err)
	}
	before := made()
	if err := e.db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := create("nva-3"); code != http.StatusConflict || errCode(out) != "VM_DELETING" || made() != before {
		t.Fatalf("for a VM being deleted: %d %v, %d made", code, out, made()-before)
	}
}

// A volume made for a VM that stops taking it while it is made is kept, detached, and the answer is the same whatever
// stopped it: VOLUME_CREATED_NOT_ATTACHED, with the code the refusal has on its own as its reason.
func TestEveryVolumeMadeButNotAttachedSaysWhy(t *testing.T) {
	moves := &fakeMoves{}
	e := newBackupEnvOn(t, true, func(d *Dependencies) { d.VMMoves = &VMMoves{Store: moves} })
	e.known(t)
	ctx := t.Context()
	for _, c := range []struct {
		reason    string
		meanwhile func(vm domain.VirtualMachine)
	}{
		{"BACKUP_IN_PROGRESS", func(vm domain.VirtualMachine) {
			if _, err := e.db.CreateVMBackup(ctx, "platform", vm.Name+"-b", vm.ID, "admin"); err != nil {
				t.Error(err)
			}
		}},
		{"VM_MOVING", func(domain.VirtualMachine) {
			moves.mu.Lock()
			moves.move = domain.VMMove{State: "Copying"}
			moves.mu.Unlock()
		}},
		{"VM_STATUS_UNAVAILABLE", func(domain.VirtualMachine) { moves.fails = "moving" }},
		{"VM_DELETING", func(vm domain.VirtualMachine) {
			if err := e.db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); err != nil {
				t.Error(err)
			}
		}},
		{"VM_NOT_FOUND", func(vm domain.VirtualMachine) {
			if err := e.db.DeleteVirtualMachine(ctx, "platform", vm.ID); err != nil {
				t.Error(err)
			}
		}},
	} {
		moves.mu.Lock()
		moves.move, moves.fails = domain.VMMove{}, ""
		moves.mu.Unlock()
		vm, _ := e.vm(t, "nwh-"+strings.ToLower(strings.ReplaceAll(c.reason, "_", "")[:8]))
		e.prov.onCreate = func() {
			e.prov.onCreate = nil
			c.meanwhile(vm)
		}
		name := vm.Name + "-v"
		code, out := e.do(t, http.MethodPost, projectBase+"/volumes", `{"name":"`+name+`","sizeGiB":1,"vmId":"`+vm.ID+`"}`)
		failure, _ := out["error"].(map[string]any)
		if code != http.StatusConflict || errCode(out) != "VOLUME_CREATED_NOT_ATTACHED" || failure["reason"] != c.reason ||
			!strings.Contains(failure["message"].(string), name) {
			t.Errorf("%s: %d %v", c.reason, code, out)
		}
		list, err := e.db.ListVolumes(ctx, "platform")
		if err != nil {
			t.Fatal(err)
		}
		kept := false
		for _, v := range list {
			kept = kept || v.Name == name && v.VMID == ""
		}
		if !kept {
			t.Errorf("%s: the volume made is not kept detached", c.reason)
		}
	}
}

// A new volume the cluster could not attach is kept, detached, and the answer says it was made: still a failure of
// the cluster (502), with VOLUME_ATTACH_FAILED as its reason.
func TestANewVolumeTheClusterCouldNotAttachSaysItWasMade(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := t.Context()
	vm, _ := e.vm(t, "ncf")
	e.prov.volumes.attachErr = errors.New("the cluster said no")
	code, out := e.do(t, http.MethodPost, projectBase+"/volumes", `{"name":"ncf-v","sizeGiB":1,"vmId":"`+vm.ID+`"}`)
	failure, _ := out["error"].(map[string]any)
	if code != http.StatusBadGateway || errCode(out) != "VOLUME_CREATED_NOT_ATTACHED" || failure["reason"] != "VOLUME_ATTACH_FAILED" ||
		!strings.Contains(failure["message"].(string), "ncf-v") || strings.Contains(failure["message"].(string), "said no") {
		t.Fatalf("%d %v", code, out)
	}
	list, err := e.db.ListVolumes(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, v := range list {
		kept = kept || v.Name == "ncf-v" && v.VMID == ""
	}
	if !kept {
		t.Fatalf("the volume made is not kept detached: %+v", list)
	}
}
