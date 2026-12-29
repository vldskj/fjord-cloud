//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

type restoredVMView struct {
	ID, RestoreState, RestoreError string
}

// listedIP is the private IP the VM list tells: a VM's own page does not carry it.
func listedIP(t *testing.T, e *env, project, id string) string {
	t.Helper()
	var list struct {
		Data []struct{ ID, PrivateIP string }
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms", nil, http.StatusOK, &list)
	for _, vm := range list.Data {
		if vm.ID == id {
			return vm.PrivateIP
		}
	}
	return ""
}

// TestVMBackups backs up a stopped Ubuntu VM (BIOS) with one volume, deletes the VM, and makes a VM from the backup:
//   - while the backup waits or runs the VM cannot start (409 BACKUP_IN_PROGRESS);
//   - the store holds one file per disk;
//   - the VM made has the same bytes on its root disk and its volume as the VM backed up, and boots and takes the
//     password that was inside its disk;
//   - with its new network card it gets its address and reaches out, and keeps its host key and its name;
//   - a running backup, cancelled, lets the VM start again; how long that takes is logged;
//   - a VM made from it whose filling is cancelled goes with its volumes when they are asked for;
//   - while the backup waits no volume is made to be attached to the VM (409 BACKUP_IN_PROGRESS).
//
// It also logs the size of the blank root disk made for the restore next to the source's: the mover needs them equal.
func TestVMBackups(t *testing.T) {
	e := newEnv(t)
	var health struct{ Backups bool }
	e.mustCall(t, http.MethodGet, "/health", nil, http.StatusOK, &health)
	if !health.Backups {
		t.Skip("this cloud has no backup store")
	}
	core := newLBCluster(t, e).core
	const project, image = backupProject, "data-ubuntu-22"
	base := "/projects/" + project
	n := time.Now().Unix() % 100000
	name, volume := fmt.Sprintf("e2e-vbk-%d", n), fmt.Sprintf("e2e-vbk-%d-data", n)
	id := project + "-" + name
	password := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	storeClaim := os.Getenv("FJORD_E2E_BACKUP_PVC")
	if storeClaim == "" {
		storeClaim = "fjord-backups"
	}
	subnet := e.someSubnet(t, project, "public")

	var made []string // VMs and backups to delete at the end, in order
	volumesOf := func(vmID string) map[string]string {
		var list struct {
			Data []struct{ ID, Name, VMID string }
		}
		e.mustCall(t, http.MethodGet, base+"/volumes", nil, http.StatusOK, &list)
		ids := map[string]string{}
		for _, v := range list.Data {
			if v.VMID == vmID || (vmID == "" && strings.HasPrefix(v.Name, name)) {
				ids[v.Name] = v.ID
			}
		}
		return ids
	}
	t.Cleanup(func() {
		for i := len(made) - 1; i >= 0; i-- {
			if strings.HasPrefix(made[i], "vm:") {
				e.deleteVM(t, project, strings.TrimPrefix(made[i], "vm:"))
			} else {
				e.deleteUntilGone(t, base+"/backups/"+made[i])
			}
		}
		for _, volumeID := range volumesOf("") {
			e.deleteUntilGone(t, base+"/volumes/"+volumeID)
		}
	})
	runtimeStatus := func(vmID string) string {
		var resp struct {
			Data struct{ RuntimeStatus string }
		}
		e.mustCall(t, http.MethodGet, base+"/vms/"+vmID, nil, http.StatusOK, &resp)
		return resp.Data.RuntimeStatus
	}
	stop := func(vmID string) {
		t.Helper()
		e.mustCall(t, http.MethodPost, base+"/vms/"+vmID+"/stop", nil, http.StatusAccepted, nil)
		eventually(t, 6*time.Minute, "VM "+vmID+" to stop", func() (bool, string) {
			s := runtimeStatus(vmID)
			return s == "Stopped", s
		})
	}
	startRefused := func(vmID, why string) {
		t.Helper()
		var out struct {
			Error struct{ Code, Message string }
		}
		code, err := e.request(http.MethodPost, base+"/vms/"+vmID+"/start", nil, &out)
		if err != nil || code != http.StatusConflict || out.Error.Code != "BACKUP_IN_PROGRESS" {
			t.Errorf("start %s: %d %s %v, want 409 BACKUP_IN_PROGRESS", why, code, out.Error.Code, err)
		}
	}
	sums := func(what string, claims ...string) []string {
		t.Helper()
		mounts := map[string]string{}
		script := ""
		for i, claim := range claims {
			mounts[fmt.Sprintf("/d%d", i)] = claim
			script += fmt.Sprintf("sha256sum /d%d/disk.img | cut -d' ' -f1; ", i)
		}
		out := runDiskPod(t, core, fmt.Sprintf("e2e-vbk-%s-%d", what, n), mounts, true, script)
		return strings.Split(strings.TrimSpace(out), "\n")
	}

	// An Ubuntu VM with a 1 GiB volume, booted once so cloud-init has set the password, then stopped.
	e.mustCall(t, http.MethodPost, base+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": "medium", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "ops", "password": password},
		"volumes":   []map[string]any{{"name": volume, "sizeGiB": 1}},
	}, http.StatusCreated, nil)
	made = append(made, "vm:"+id)
	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	c.loginAs("ops", password)
	if rc, out := c.run("cloud-init status --wait", 10*time.Minute); rc != 0 && rc != 2 {
		t.Fatalf("cloud-init: exit %d\n%s", rc, out)
	}
	// What a new instance of cloud-init would change, to see that the VM made from the backup keeps it.
	kept := func(c *console) string {
		t.Helper()
		// The quotes split the marker in the echoed command line, so only the real output matches it.
		_, out := c.run(`echo "KE""PT=$(ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub | cut -d' ' -f2),$(hostname)="`, 30*time.Second)
		i := strings.Index(out, "KEPT=")
		if i < 0 {
			t.Fatalf("no host key or name: %q", out)
		}
		return strings.SplitN(out[i+len("KEPT="):], "=", 2)[0]
	}
	sourceKept := kept(c)
	stop(id)
	volumeID := volumesOf(id)[volume]
	if volumeID == "" {
		t.Fatalf("the VM's volume %s is not listed", volume)
	}
	// Random bytes on the volume, so its sum says the bytes came back and not only the zeros.
	runDiskPod(t, core, fmt.Sprintf("e2e-vbk-write-%d", n), map[string]string{"/d": claimOf(volumeID)}, false,
		"dd if=/dev/urandom of=/d/disk.img bs=1M count=32 conv=notrunc 2>/dev/null && sync")
	rootClaim := kubevirt.RootDiskName(id, 0)
	before := sums("src", rootClaim, claimOf(volumeID))
	sourceRootSize := runDiskPod(t, core, fmt.Sprintf("e2e-vbk-srcsize-%d", n), map[string]string{"/d": rootClaim}, true,
		"stat -c %s /d/disk.img")
	t.Logf("source disks: root %s, volume %s", before[0], before[1])

	// The backup holds the VM from the moment it is asked for.
	var created struct{ Data struct{ ID string } }
	e.mustCall(t, http.MethodPost, base+"/backups", map[string]any{"name": name, "vmId": id}, http.StatusCreated, &created)
	b := created.Data.ID
	made = append(made, b)
	startRefused(id, "while its backup waits or runs")
	// Nor is a new volume made for it then: the answer refuses before anything is made.
	var refused struct {
		Error struct{ Code string }
	}
	extra := name + "-x"
	if code, err := e.request(http.MethodPost, base+"/volumes", map[string]any{"name": extra, "sizeGiB": 1, "vmId": id}, &refused); err != nil ||
		code != http.StatusConflict || refused.Error.Code != "BACKUP_IN_PROGRESS" {
		t.Errorf("a new volume for a VM backed up: %d %s %v, want 409 BACKUP_IN_PROGRESS", code, refused.Error.Code, err)
	}
	if _, made := volumesOf("")[extra]; made {
		t.Errorf("volume %s was made for a VM backed up", extra)
	}
	e.waitBackup(t, b, "Ready")
	listing := runDiskPod(t, core, fmt.Sprintf("e2e-vbk-store-%d", n), map[string]string{"/s": storeClaim}, true,
		"ls /s/"+project+"/"+b)
	for _, file := range []string{"backup.json", "disk-0.img.gz", "disk-1.img.gz"} {
		if !strings.Contains(listing, file) {
			t.Errorf("the backup has no %s: %q", file, listing)
		}
	}

	// The original goes; a VM made from the backup brings its disks back.
	e.deleteVM(t, project, id)
	made = made[1:]
	e.deleteUntilGone(t, base+"/volumes/"+volumeID)
	var restored struct{ Data struct{ ID string } }
	e.mustCall(t, http.MethodPost, base+"/backups/"+b+"/vms", map[string]any{"name": name + "-r", "subnetId": subnet},
		http.StatusCreated, &restored)
	rid := restored.Data.ID
	made = append(made, "vm:"+rid)
	eventually(t, 20*time.Minute, "the VM made from the backup to be filled", func() (bool, string) {
		var got struct {
			Data struct{ VirtualMachine restoredVMView }
		}
		e.mustCall(t, http.MethodGet, base+"/vms/"+rid, nil, http.StatusOK, &got)
		vm := got.Data.VirtualMachine
		if vm.RestoreState == "Failed" || vm.RestoreState == "Held" {
			t.Fatalf("the restore is %s: %s", vm.RestoreState, vm.RestoreError)
		}
		return vm.RestoreState == "", vm.RestoreState
	})
	rootSize := runDiskPod(t, core, fmt.Sprintf("e2e-vbk-size-%d", n), map[string]string{"/d": kubevirt.RootDiskName(rid, 0)}, true,
		"stat -c %s /d/disk.img")
	t.Logf("root disk.img: %s bytes restored, %s backed up", rootSize, sourceRootSize)
	restoredVolume := ""
	for _, v := range volumesOf(rid) {
		restoredVolume = v
	}
	if restoredVolume == "" {
		t.Fatal("the VM made from the backup has no volume")
	}
	after := sums("dst", kubevirt.RootDiskName(rid, 0), claimOf(restoredVolume))
	if after[0] != before[0] || after[1] != before[1] {
		t.Errorf("the restored disks are %v, the backed up ones %v", after, before)
	}

	// It boots, and takes the password that was in its disk: cloud-init does not set accounts up again.
	e.mustCall(t, http.MethodPost, base+"/vms/"+rid+"/start", nil, http.StatusAccepted, nil)
	e.waitRunning(t, project, rid)
	rc := e.openConsole(t, project, rid)
	rc.loginAs("ops", password)
	if code, out := rc.run("cloud-init status --wait", 10*time.Minute); code != 0 && code != 2 {
		t.Fatalf("cloud-init in the VM made from the backup: exit %d\n%s", code, out)
	}
	// Its network card is new: it gets the address it was given, and reaches out.
	eventually(t, 3*time.Minute, "the VM made from the backup to have its address", func() (bool, string) {
		_, out := rc.run("ip -4 -o addr show scope global | awk '{print $4}'", 20*time.Second)
		ip := listedIP(t, e, project, rid)
		return ip != "" && strings.Contains(out, ip+"/"), fmt.Sprintf("listed %q, in the guest %s", ip, out)
	})
	if code, out := rc.run("curl -sS -m 10 -o /dev/null https://www.cloudflare.com", 20*time.Second); code != 0 {
		t.Fatalf("the VM made from the backup does not reach out: exit %d\n%s", code, out)
	}
	if now := kept(rc); now != sourceKept {
		t.Errorf("host key and name: %q, backed up %q", now, sourceKept)
	}
	// Its root file system still fills its disk, and growpart, one of the few modules it keeps, ran at this boot.
	_, out := rc.run(`echo "GR""OW=$(lsblk -bdno SIZE /dev/vda),$(findmnt -bno SIZE /),`+
		`$(sudo tac /var/log/cloud-init.log | sed '/running .init. at/q' | grep -c growpart)="`, 30*time.Second)
	var disk, root float64
	var growpart int
	if i := strings.Index(out, "GROW="); i < 0 {
		t.Errorf("no sizes: %q", out)
	} else if _, err := fmt.Sscanf(strings.ReplaceAll(out[i+len("GROW="):], ",", " "), "%g %g %d", &disk, &root, &growpart); err != nil ||
		root < 0.9*disk || growpart == 0 {
		t.Errorf("disk %g bytes, root file system %g, growpart lines at this boot %d (%v)", disk, root, growpart, err)
	}

	// A running backup of it, cancelled, lets it start again once its pod is gone.
	stop(rid)
	// The status says Stopped a little before the VM's instance is gone, and a backup is refused until it is.
	stopped := time.Now()
	eventually(t, 2*time.Minute, "the stopped VM to be free for a backup", func() (bool, string) {
		var raw json.RawMessage
		code := e.call(t, http.MethodPost, base+"/backups", map[string]any{"name": name + "-c", "vmId": rid}, &raw)
		if code == http.StatusConflict && strings.Contains(string(raw), "VM_RUNNING") {
			return false, string(raw)
		}
		if code != http.StatusCreated {
			t.Fatalf("back up the stopped VM: %d %s", code, raw)
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatal(err)
		}
		return true, ""
	})
	t.Logf("a backup was taken %s after the status said Stopped", time.Since(stopped).Round(100*time.Millisecond))
	cb := created.Data.ID
	made = append(made, cb)
	eventually(t, 10*time.Minute, "the second backup to start", func() (bool, string) {
		var got struct{ Data backupView }
		e.mustCall(t, http.MethodGet, base+"/backups/"+cb, nil, http.StatusOK, &got)
		return got.Data.Status == "Running", got.Data.Status
	})
	time.Sleep(15 * time.Second)
	cancelled := time.Now()
	e.mustCall(t, http.MethodDelete, base+"/backups/"+cb, nil, http.StatusAccepted, nil)
	// The lock holds until the backup's pod is gone; a pod that ends within the request is not seen here.
	eventually(t, 10*time.Minute, "the cancelled backup to let the VM go", func() (bool, string) {
		code, err := e.request(http.MethodPost, base+"/vms/"+rid+"/start", nil, nil)
		if err != nil {
			return false, err.Error()
		}
		return code == http.StatusAccepted, fmt.Sprint(code)
	})
	t.Logf("a cancelled running backup let the VM start after %s", time.Since(cancelled).Round(time.Second))

	// A VM made from the backup whose filling is cancelled goes with its volumes when they are asked for: the volumes'
	// own delete does not wait on the VM's ended restore. Only GETs follow the delete, so a volume left is seen.
	e.deleteVM(t, project, rid)
	made = slices.DeleteFunc(made, func(m string) bool { return m == "vm:"+rid })
	var again struct{ Data struct{ ID string } }
	e.mustCall(t, http.MethodPost, base+"/backups/"+b+"/vms", map[string]any{"name": name + "-c", "subnetId": subnet},
		http.StatusCreated, &again)
	cid := again.Data.ID
	made = append(made, "vm:"+cid)
	if code, err := e.request(http.MethodPost, base+"/vms/"+cid+"/restore/cancel", nil, nil); err != nil ||
		(code != http.StatusAccepted && code != http.StatusNoContent) {
		t.Fatalf("cancel the VM's restore: %d %v", code, err)
	}
	ended := ""
	eventually(t, 10*time.Minute, "the cancelled VM restore to end", func() (bool, string) {
		var got struct {
			Data struct{ VirtualMachine restoredVMView }
		}
		e.mustCall(t, http.MethodGet, base+"/vms/"+cid, nil, http.StatusOK, &got)
		ended = got.Data.VirtualMachine.RestoreState
		return ended == "Failed" || ended == "Held" || ended == "", ended
	})
	if ended == "" {
		t.Log("the restore was done before the cancel came: its VM's delete is not one of an ended restore")
	}
	going := volumesOf(cid)
	if len(going) == 0 {
		t.Fatal("the VM made from the backup has no volume")
	}
	ids := make([]string, 0, len(going))
	for _, id := range going {
		ids = append(ids, id)
	}
	if code, err := e.request(http.MethodDelete, base+"/vms/"+cid+"?volumes="+strings.Join(ids, ","), nil, nil); err != nil ||
		(code != http.StatusAccepted && code != http.StatusNoContent) {
		t.Fatalf("delete the VM with its volumes: %d %v", code, err)
	}
	for _, path := range append([]string{base + "/vms/" + cid}, func() (paths []string) {
		for _, id := range ids {
			paths = append(paths, base+"/volumes/"+id)
		}
		return
	}()...) {
		eventually(t, 10*time.Minute, path+" to go", func() (bool, string) {
			code, err := e.request(http.MethodGet, path, nil, nil)
			return err == nil && code == http.StatusNotFound, fmt.Sprintf("%d %v", code, err)
		})
	}
	made = slices.DeleteFunc(made, func(m string) bool { return m == "vm:"+cid })
	t.Logf("a VM whose restore ended %q went with its %d volume(s)", ended, len(ids))
}
