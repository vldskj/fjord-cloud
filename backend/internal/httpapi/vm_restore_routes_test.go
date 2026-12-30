package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// readyVMBackup backs up a stopped VM with a volume, copied.
func (e *backupEnv) readyVMBackup(t *testing.T, name string) domain.Backup {
	t.Helper()
	ctx := context.Background()
	vm, _ := e.vm(t, name)
	b, err := e.db.CreateVMBackup(ctx, "platform", name+"-b", vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}, {File: "disk-1.img.gz"}}, ""); err != nil {
		t.Fatal(err)
	}
	return b
}

// A VM is made from a ready backup of a VM, stopped, with blank disks for the line to fill. Until then it cannot be
// started or deleted; a waiting one is cancelled at once and can then be deleted; a held one is kept as it is.
func TestVMRestoreRoutes(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	b := e.readyVMBackup(t, "vrr")
	restore := func(backupID, body string) (int, map[string]any) {
		return e.do(t, http.MethodPost, projectBase+"/backups/"+backupID+"/vms", body)
	}
	code, out := restore(b.ID, `{"name":"vrr-new"}`)
	if code != http.StatusCreated || data(out)["restoreState"] != domain.RestoreQueued || data(out)["sourceBackupId"] != b.ID {
		t.Fatalf("restore: %d %v", code, out)
	}
	id := data(out)["id"].(string)
	if len(e.prov.plans) != 1 || !e.prov.plans[0].FromBackup || e.prov.plans[0].CloudInit != nil || len(e.prov.plans[0].Volumes) != 1 ||
		len(e.prov.volumes.created) != 1 || e.prov.volumes.created[0] != e.prov.plans[0].Volumes[0].ID {
		t.Fatalf("made in the cluster: %+v %+v", e.prov.plans, e.prov.volumes)
	}
	if code, out := restore(b.ID, `{"name":"vrr-new"}`); code != http.StatusConflict || errCode(out) != "VM_NAME_TAKEN" {
		t.Fatalf("same name: %d %v", code, out)
	}
	if code, out := restore(b.ID, `{"name":"Bad Name"}`); code != http.StatusBadRequest || errCode(out) != "INVALID_VM_NAME" {
		t.Fatalf("bad name: %d %v", code, out)
	}
	volumeBackup := e.readyBackup(t, "vrr-vol")
	if code, out := restore(volumeBackup.ID, `{"name":"vrr-v"}`); code != http.StatusBadRequest || errCode(out) != "BACKUP_NOT_VM" {
		t.Fatalf("from a volume's backup: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodPost, projectBase+"/backups/"+b.ID+"/volumes", `{"name":"vrr-vol-new"}`); code != http.StatusBadRequest || errCode(out) != "BACKUP_NOT_VOLUME" {
		t.Fatalf("a volume from a VM's backup: %d %v", code, out)
	}
	if code, out := restore("platform-nope", `{"name":"vrr-n"}`); code != http.StatusNotFound || errCode(out) != "BACKUP_NOT_FOUND" {
		t.Fatalf("no such backup: %d %v", code, out)
	}

	vmPath := projectBase + "/vms/" + id
	if code, out := e.do(t, http.MethodGet, vmPath+"/backup-estimate", ""); code != http.StatusOK || data(out)["seconds"] == nil {
		t.Fatalf("estimate: %d %v", code, out)
	}
	refused := func(what, method, path string) {
		t.Helper()
		if code, out := e.do(t, method, path, ""); code != http.StatusConflict || errCode(out) != "VM_RESTORING" {
			t.Errorf("%s: %d %v", what, code, out)
		}
	}
	refused("start", http.MethodPost, vmPath+"/start")
	refused("delete", http.MethodDelete, vmPath)
	if code, out := e.do(t, http.MethodPost, vmPath+"/restore/accept", ""); code != http.StatusConflict || errCode(out) != "RESTORE_NOT_HELD" {
		t.Fatalf("keep a waiting one: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodDelete, projectBase+"/backups/"+b.ID, ""); code != http.StatusConflict || errCode(out) != "BACKUP_IN_USE" ||
		!strings.Contains(out["error"].(map[string]any)["message"].(string), "vrr-new") {
		t.Fatalf("delete its backup: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodPost, vmPath+"/restore/cancel", ""); code != http.StatusNoContent {
		t.Fatalf("cancel a waiting one: %d %v", code, out)
	}
	if vm, _ := e.db.GetVirtualMachine(context.Background(), "platform", id); vm.RestoreState != domain.RestoreFailed || vm.RestoreError != storepkg.RestoreCancelled {
		t.Fatalf("cancelled %+v", vm)
	}
	if code, out := e.do(t, http.MethodPost, vmPath+"/restore/cancel", ""); code != http.StatusConflict || errCode(out) != "RESTORE_NOT_RUNNING" {
		t.Fatalf("cancel again: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodDelete, vmPath, ""); code >= 300 {
		t.Fatalf("delete once cancelled: %d %v", code, out)
	}
	// The volume it was made with goes with it, unasked: it was never anything but this VM's.
	madeVolume := e.prov.plans[0].Volumes[0].ID
	if _, err := e.db.GetVolume(context.Background(), "platform", madeVolume); err == nil {
		going, err := e.db.ListVolumesGoingWithVM(context.Background(), "platform", id)
		if err != nil || len(going) != 1 || going[0].ID != madeVolume {
			t.Fatalf("its volume does not go with it: %+v %v", going, err)
		}
	}

	code, out = restore(b.ID, `{"name":"vrr-held"}`)
	if code != http.StatusCreated {
		t.Fatalf("restore: %d %v", code, out)
	}
	held := data(out)["id"].(string)
	if err := e.db.HoldQueuedVMRestore(context.Background(), held, "found running"); err != nil {
		t.Fatal(err)
	}
	refused("start a held one", http.MethodPost, projectBase+"/vms/"+held+"/start")
	code, out = e.do(t, http.MethodPost, projectBase+"/vms/"+held+"/restore/accept", "")
	if code != http.StatusOK || data(out)["restoreState"] != nil {
		t.Fatalf("keep it: %d %v", code, out)
	}

	// One the cluster could not make fails, and is left for its owner to delete.
	e.prov.createErr = errors.New("cluster down")
	if code, out := restore(b.ID, `{"name":"vrr-failed"}`); code != http.StatusBadGateway || errCode(out) != "VM_PROVISION_FAILED" {
		t.Fatalf("not made: %d %v", code, out)
	}
	vms, _ := e.db.ListVirtualMachines(context.Background(), "platform")
	for _, vm := range vms {
		if vm.Name == "vrr-failed" && (vm.RestoreState != domain.RestoreFailed || vm.RestoreReason != "VM_NOT_MADE") {
			t.Fatalf("not made, not failed: %+v", vm)
		}
	}
}

// A VM made from a backup whose filling was cancelled, failed or is held goes with the volumes chosen, to the end: the
// volume's own delete does not wait on the VM's ended restore.
func TestARestoredVMGoesWithItsVolumesHoweverTheRestoreEnded(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	ctx := t.Context()
	src, _ := e.vm(t, "vgo")
	b, err := e.db.CreateVMBackup(ctx, "platform", "vgo-b", src.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}, {File: "disk-1.img.gz"}}, ""); err != nil {
		t.Fatal(err)
	}
	if b, err = e.db.GetBackup(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	for name, end := range map[string]func(domain.VirtualMachineProvisioningPlan) error{
		"cancelled": func(p domain.VirtualMachineProvisioningPlan) error {
			return e.db.FailQueuedVMRestore(ctx, p.VirtualMachine.ID, storepkg.RestoreCancelled)
		},
		"failed": func(p domain.VirtualMachineProvisioningPlan) error {
			w := domain.BackupWork{Kind: storepkg.BackupWorkRestoreVM, Backup: b, VM: p.VirtualMachine, Volumes: p.Volumes}
			if err := e.db.StartBackupWork(ctx, w); err != nil {
				return err
			}
			return e.db.FinishVMRestore(ctx, p.VirtualMachine.ID, "disk 0 differs from its backup")
		},
		"held": func(p domain.VirtualMachineProvisioningPlan) error {
			return e.db.HoldQueuedVMRestore(ctx, p.VirtualMachine.ID, "looked at")
		},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := e.db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vgo-" + name}, b)
			if err != nil {
				t.Fatal(err)
			}
			if err := end(made); err != nil {
				t.Fatal(err)
			}
			id, volume := made.VirtualMachine.ID, made.Volumes[0].ID
			e.states[volume] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable} // the cluster has let it go with the VM
			code, out := e.do(t, http.MethodDelete, projectBase+"/vms/"+id+"?volumes="+volume, "")
			t.Logf("delete: %d %v", code, out)
			if code != http.StatusNoContent && code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			if _, err := e.db.GetVolume(ctx, "platform", volume); !errors.Is(err, storepkg.ErrVolumeNotFound) {
				t.Fatalf("the volume is still there: %v", err)
			}
		})
	}
}
