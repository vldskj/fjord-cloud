package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// vm makes a VM in the database, with a volume attached.
func (e *backupEnv) vm(t *testing.T, name string) (domain.VirtualMachine, domain.Volume) {
	t.Helper()
	ctx := context.Background()
	plan, err := e.db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: name, ImageID: "platform-cirros", MachineTypeID: "small"})
	if err != nil {
		t.Fatal(err)
	}
	v := e.volume(t, name+"-data")
	if err := e.db.AttachVolume(ctx, "platform", v.ID, plan.VirtualMachine.ID); err != nil {
		t.Fatal(err)
	}
	return plan.VirtualMachine, v
}

// A VM is backed up only once it is stopped. From then until the copy ends or is cancelled, it cannot be started,
// restarted or deleted, nor its volumes attached, detached or its root disk snapshotted; the answer names the backup.
func TestVMBackupRoutes(t *testing.T) {
	e := newBackupEnv(t, true)
	e.known(t)
	vm, v := e.vm(t, "vbk")
	other := e.volume(t, "vbk-other")
	post := func(body string) (int, map[string]any) { return e.do(t, http.MethodPost, projectBase+"/backups", body) }
	for _, body := range []string{`{"name":"b0"}`, `{"name":"b0","vmId":"` + vm.ID + `","volumeId":"` + v.ID + `"}`} {
		if code, out := post(body); code != http.StatusBadRequest || errCode(out) != "INVALID_BACKUP_SOURCE" {
			t.Fatalf("%s: %d %v", body, code, out)
		}
	}
	if code, out := post(`{"name":"b1","vmId":"` + vm.ID + `"}`); code != http.StatusConflict || errCode(out) != "VM_RUNNING" {
		t.Fatalf("running: %d %v", code, out)
	}
	if code, out := post(`{"name":"b1","vmId":"platform-nope"}`); code != http.StatusNotFound || errCode(out) != "VM_NOT_FOUND" {
		t.Fatalf("no such VM: %d %v", code, out)
	}
	e.snaps.halted[vm.ID] = true
	code, out := post(`{"name":"b1","vmId":"` + vm.ID + `"}`)
	if code != http.StatusCreated || data(out)["kind"] != domain.BackupKindVM || data(out)["sourceId"] != vm.ID {
		t.Fatalf("create: %d %v", code, out)
	}
	if parts, _ := data(out)["parts"].([]any); len(parts) != 2 {
		t.Fatalf("parts %v", data(out)["parts"])
	}
	id := data(out)["id"].(string)

	refused := func(what, method, path, body string) {
		t.Helper()
		code, out := e.do(t, method, path, body)
		msg, _ := out["error"].(map[string]any)["message"].(string)
		if code != http.StatusConflict || errCode(out) != "BACKUP_IN_PROGRESS" || !strings.Contains(msg, "b1") {
			t.Errorf("%s: %d %v", what, code, out)
		}
	}
	vmPath := projectBase + "/vms/" + vm.ID
	refused("second backup", http.MethodPost, projectBase+"/backups", `{"name":"b2","vmId":"`+vm.ID+`"}`)
	refused("start", http.MethodPost, vmPath+"/start", "")
	refused("restart", http.MethodPost, vmPath+"/restart", "")
	refused("delete", http.MethodDelete, vmPath, "")
	refused("detach", http.MethodPost, projectBase+"/volumes/"+v.ID+"/detach", "")
	refused("attach", http.MethodPost, projectBase+"/volumes/"+other.ID+"/attach", `{"vmId":"`+vm.ID+`"}`)
	refused("root disk snapshot", http.MethodPost, projectBase+"/snapshots", `{"name":"s1","vmId":"`+vm.ID+`"}`)
	refused("volume snapshot", http.MethodPost, projectBase+"/snapshots", `{"name":"s2","volumeId":"`+v.ID+`"}`)
	refused("image from the VM", http.MethodPost, projectBase+"/images", `{"name":"i1","source":"vm","vmId":"`+vm.ID+`"}`)
	if len(e.prov.startedVMs) != 0 || len(e.prov.deletedVMs) != 0 || len(e.prov.restartedVMs) != 0 || len(e.prov.volumes.detached) != 0 {
		t.Fatalf("the cluster was asked: %+v", e.prov)
	}
	// Cancelled while it waits, it goes at once, and the VM starts.
	if code, out := e.do(t, http.MethodDelete, projectBase+"/backups/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if code, out := e.do(t, http.MethodPost, vmPath+"/start", ""); code != http.StatusAccepted {
		t.Fatalf("start after cancel: %d %v", code, out)
	}
}
