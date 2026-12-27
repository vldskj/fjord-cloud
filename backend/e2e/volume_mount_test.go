//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestVolumesMountedAtFirstBoot is about mountVolumes: a new VM's volume is formatted and mounted at /mnt/<name> at
// its first boot, stays mounted across a reboot, takes no writes on the root disk while it is not mounted, and is not
// formatted again when cloud-init runs again. A volume made from a snapshot of it holds the same data.
// It takes Ubuntu, which runs cloud-init and has a password login.
func TestVolumesMountedAtFirstBoot(t *testing.T) {
	e := newEnv(t)
	const project, image = "data", "data-ubuntu-22"
	n := time.Now().Unix() % 100000
	name, volume := fmt.Sprintf("e2e-mount-%d", n), fmt.Sprintf("e2e-mount-%d-data", n)
	id, vmPath := project+"-"+name, "/projects/"+project+"/vms/"+project+"-"+name
	password := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	mnt := "/mnt/" + volume
	var volumes struct {
		Data []struct {
			ID, Name, VMID, DevicePath string
		} `json:"data"`
	}
	devicePath := func(name string) string {
		for _, v := range volumes.Data {
			if v.Name == name {
				return v.DevicePath
			}
		}
		return ""
	}
	volumeIDs := func() map[string]string {
		e.call(t, http.MethodGet, "/projects/"+project+"/volumes", nil, &volumes)
		ids := map[string]string{}
		for _, v := range volumes.Data {
			ids[v.Name] = v.ID
		}
		return ids
	}
	// The subnet first: cleanups run last first, and a subnet is deleted only once the VM on it is gone.
	subnet := e.someSubnet(t, project, "public")
	t.Cleanup(func() {
		e.deleteVM(t, project, id)
		for name, volumeID := range volumeIDs() {
			if strings.HasPrefix(name, fmt.Sprintf("e2e-mount-%d", n)) {
				e.deleteUntilGone(t, "/projects/"+project+"/volumes/"+volumeID)
			}
		}
	})
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": "medium", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "ops", "password": password},
		"volumes":   []map[string]any{{"name": volume, "sizeGiB": 1}}, "mountVolumes": true,
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)

	c := e.openConsole(t, project, id)
	c.loginAs("ops", password)
	must := func(cmd string, timeout time.Duration) string {
		t.Helper()
		rc, out := c.run(cmd, timeout)
		if rc != 0 {
			t.Fatalf("%s: exit %d\n%s", cmd, rc, out)
		}
		return out
	}
	// 2 is done with warnings ("degraded"), which some images give for their own reasons.
	waitCloudInit := func() {
		t.Helper()
		if rc, out := c.run("cloud-init status --wait --long", 10*time.Minute); rc != 0 && rc != 2 {
			t.Fatalf("cloud-init: exit %d\n%s", rc, out)
		}
	}
	waitCloudInit()
	if out := must("findmnt -n -o FSTYPE "+mnt, 20*time.Second); !strings.Contains(out, "ext4") {
		t.Fatalf("%s is not an ext4 mount:\n%s", mnt, out)
	}
	must("echo kept | sudo tee "+mnt+"/data >/dev/null && sync", 20*time.Second)

	// Not mounted, the mount point takes nothing: what is written there would land on the root disk.
	must("sudo umount "+mnt, 20*time.Second)
	if rc, _ := c.run("sudo touch "+mnt+"/stray", 20*time.Second); rc == 0 {
		t.Error("the mount point took a write while the volume was not mounted")
	}
	must("sudo mount "+mnt, 20*time.Second)

	// cloud-init runs again, as for a new instance; within the hour it may format in, the volume was seen already.
	c.send("sudo cloud-init clean --logs --reboot\n")
	time.Sleep(20 * time.Second)
	c = e.openConsole(t, project, id)
	c.loginAs("ops", password)
	waitCloudInit()
	if out := must("cat "+mnt+"/data", 20*time.Second); !strings.Contains(out, "kept") {
		t.Fatalf("the data went after cloud-init ran again:\n%s", out)
	}
	if out := must("grep -c '^# fjord volume$' /etc/fstab", 20*time.Second); !strings.Contains(out, "1") {
		t.Errorf("fjord entries in fstab after cloud-init ran again:\n%s", out)
	}

	// A restart from outside: the volume is mounted from fstab.
	e.mustCall(t, http.MethodPost, vmPath+"/restart", nil, http.StatusAccepted, nil)
	time.Sleep(20 * time.Second)
	e.waitRunning(t, project, id)
	c = e.openConsole(t, project, id)
	c.loginAs("ops", password)
	if out := must("cat "+mnt+"/data", 2*time.Minute); !strings.Contains(out, "kept") {
		t.Fatalf("the volume is not mounted after a restart:\n%s", out)
	}

	// A volume made from a snapshot of it holds the data; attached later, it is mounted by hand. A volume on a running
	// VM is not snapshotted, so the VM is stopped for it and started again.
	e.mustCall(t, http.MethodPost, vmPath+"/stop", nil, http.StatusAccepted, nil)
	eventually(t, 5*time.Minute, "the VM to stop", func() (bool, string) {
		var vm struct {
			Data struct {
				RuntimeStatus string `json:"runtimeStatus"`
			} `json:"data"`
		}
		e.call(t, http.MethodGet, vmPath, nil, &vm)
		return vm.Data.RuntimeStatus == "Stopped", vm.Data.RuntimeStatus
	})
	var snapshot struct {
		Data  struct{ ID, Status string }    `json:"data"`
		Error struct{ Code, Message string } `json:"error"`
	}
	// The VM shows as stopped a moment before its VMI is gone, and until then the volume is still in use: wait that out.
	stopped := time.Now()
	var code int
	for {
		snapshot.Error.Code, snapshot.Error.Message = "", ""
		code = e.call(t, http.MethodPost, "/projects/"+project+"/snapshots", map[string]any{"name": volume + "-snap", "volumeId": volumeIDs()[volume]}, &snapshot)
		if code != http.StatusConflict || snapshot.Error.Code != "VOLUME_IN_USE" || time.Since(stopped) > 3*time.Minute {
			break
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("snapshot asked %v after the VM showed as stopped: %d %s", time.Since(stopped).Round(time.Second), code, snapshot.Error.Code)
	if code == http.StatusServiceUnavailable {
		t.Log("this cluster has no snapshots; the snapshot part is not tried")
		return
	}
	if code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("snapshot: %d %s %s", code, snapshot.Error.Code, snapshot.Error.Message)
	}
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/snapshots/"+snapshot.Data.ID) })
	eventually(t, 10*time.Minute, "the snapshot to be ready", func() (bool, string) {
		e.call(t, http.MethodGet, "/projects/"+project+"/snapshots/"+snapshot.Data.ID, nil, &snapshot)
		return snapshot.Data.Status == "Ready", snapshot.Data.Status
	})
	e.mustCall(t, http.MethodPost, vmPath+"/start", nil, http.StatusAccepted, nil)
	e.waitRunning(t, project, id)
	c = e.openConsole(t, project, id)
	c.loginAs("ops", password)
	copied := volume + "-copy"
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/volumes", map[string]any{"name": copied, "snapshotId": snapshot.Data.ID}, http.StatusCreated, nil)
	copyID := volumeIDs()[copied]
	eventually(t, 10*time.Minute, "the copy to attach", func() (bool, string) {
		code := e.call(t, http.MethodPost, "/projects/"+project+"/volumes/"+copyID+"/attach", map[string]any{"vmId": id}, nil)
		return code == http.StatusNoContent, fmt.Sprint(code)
	})
	volumeIDs()
	device := devicePath(copied)
	if device == "" {
		t.Fatal("the attached copy has no device path")
	}
	out := must("for i in $(seq 60); do [ -e "+device+" ] && break; sleep 2; done; sudo mkdir -p /mnt/copy && sudo mount -o ro "+device+" /mnt/copy && cat /mnt/copy/data", 3*time.Minute)
	if !strings.Contains(out, "kept") {
		t.Errorf("the volume made from a snapshot does not hold the data:\n%s", out)
	}
	must("sudo umount /mnt/copy", 20*time.Second)
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/volumes/"+copyID+"/detach", map[string]any{}, http.StatusNoContent, nil)
}
