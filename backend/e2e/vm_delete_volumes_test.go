//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestVMDeleteTakesTheVolumesAskedFor deletes two VMs at once, each asked to take some of its volumes, while the API
// restarts. The volumes asked for go, one with a snapshot too (the snapshot stays); the one not asked for stays with
// what was written on it. A snapshot of the root disk stays too, no longer tied to the VM, and a volume made of it
// after the VM is gone holds what was written on the root disk. Only small blank volumes, and everything made here is named with one prefix and is gone at
// the end.
func TestVMDeleteTakesTheVolumesAskedFor(t *testing.T) {
	e := newEnv(t)
	cluster := newLBCluster(t, e)
	const project = "platform"
	prefix := fmt.Sprintf("e2e-vdv-%d", time.Now().Unix()%100000)
	base := "/projects/" + project
	subnet := e.someSubnet(t, project, "public")

	type volume struct {
		ID, Name, Status, VMID, DevicePath string
	}
	ours := func() map[string]volume {
		var out struct {
			Data []volume `json:"data"`
		}
		e.call(t, http.MethodGet, base+"/volumes", nil, &out)
		m := map[string]volume{}
		for _, v := range out.Data {
			if strings.HasPrefix(v.Name, prefix) {
				m[v.Name] = v
			}
		}
		return m
	}
	snapshots := []string{}
	t.Cleanup(func() {
		for _, id := range snapshots {
			e.deleteUntilGone(t, base+"/snapshots/"+id)
		}
		for _, v := range ours() {
			e.deleteUntilGone(t, base+"/volumes/"+v.ID)
		}
		if left := ours(); len(left) != 0 {
			t.Errorf("volumes left: %v", left)
		}
	})
	// CirrOS takes no account settings; its own login works.
	makeVM := func(name string) string {
		id := project + "-" + name
		t.Cleanup(func() { e.deleteVM(t, project, id) })
		e.mustCall(t, http.MethodPost, base+"/vms", map[string]any{
			"name": name, "imageId": "platform-cirros", "machineTypeId": "small", "subnetId": subnet, "cloudInit": map[string]string{},
		}, http.StatusCreated, nil)
		return id
	}
	addVolume := func(name, vmID string) volume {
		e.mustCall(t, http.MethodPost, base+"/volumes", map[string]any{"name": name, "sizeGiB": 1, "vmId": vmID}, http.StatusCreated, nil)
		var v volume
		eventually(t, 5*time.Minute, name+" to be in use", func() (bool, string) {
			v = ours()[name]
			return v.Status == "InUse" && v.DevicePath != "", v.Status
		})
		return v
	}

	a, b := makeVM(prefix+"-a"), makeVM(prefix+"-b")
	e.waitRunning(t, project, a)
	e.waitRunning(t, project, b)
	kept := addVolume(prefix+"-kept", a)
	snapped := addVolume(prefix+"-snapped", a)
	other := addVolume(prefix+"-other", b)

	mark := prefix + "-mark"
	c := e.openConsole(t, project, a)
	c.login()
	if rc, out := c.run(fmt.Sprintf("printf %s | sudo dd of=%s bs=512 count=1 conv=fsync", mark, c.guestDisk(kept.DevicePath)), time.Minute); rc != 0 {
		t.Fatalf("write the mark: %d %s", rc, out)
	}
	// And one on the root disk, to read back from a volume made of its snapshot once the VM is gone.
	rootMark := prefix + "-rootmark"
	if rc, out := c.run(fmt.Sprintf("echo %s | sudo tee /fjord-root-mark >/dev/null && sync", rootMark), time.Minute); rc != 0 {
		t.Fatalf("write the root mark: %d %s", rc, out)
	}

	// A snapshot of a volume on a stopped VM.
	e.mustCall(t, http.MethodPost, base+"/vms/"+a+"/stop", nil, http.StatusAccepted, nil)
	var snap struct {
		Data struct{ ID, Status string } `json:"data"`
	}
	eventually(t, 5*time.Minute, "a snapshot of "+snapped.Name, func() (bool, string) {
		code, _ := e.request(http.MethodPost, base+"/snapshots", map[string]string{"name": prefix + "-snap", "volumeId": snapped.ID}, &snap)
		return code == http.StatusCreated, fmt.Sprint(code)
	})
	snapshots = append(snapshots, snap.Data.ID)
	eventually(t, 10*time.Minute, "the snapshot to be ready", func() (bool, string) {
		e.call(t, http.MethodGet, base+"/snapshots/"+snap.Data.ID, nil, &snap)
		return snap.Data.Status == "Ready", snap.Data.Status
	})
	// And one of its root disk, which stays when the VM goes.
	var root struct {
		Data struct{ ID, Status string } `json:"data"`
	}
	e.mustCall(t, http.MethodPost, base+"/snapshots", map[string]string{"name": prefix + "-root", "vmId": a}, http.StatusCreated, &root)
	snapshots = append(snapshots, root.Data.ID)
	eventually(t, 10*time.Minute, "the root disk snapshot to be ready", func() (bool, string) {
		e.call(t, http.MethodGet, base+"/snapshots/"+root.Data.ID, nil, &root)
		return root.Data.Status == "Ready", root.Data.Status
	})

	// Both at once, then the API restarts while the cluster lets them go.
	e.mustCall(t, http.MethodDelete, base+"/vms/"+a+"?volumes="+snapped.ID, nil, http.StatusAccepted, nil)
	e.mustCall(t, http.MethodDelete, base+"/vms/"+b+"?volumes="+other.ID, nil, http.StatusAccepted, nil)
	pods, err := cluster.core.CoreV1().Pods("fjord-system").List(context.Background(), metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=fjord-api"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("the API's pods: %v", err)
	}
	for _, pod := range pods.Items {
		if err := cluster.core.CoreV1().Pods("fjord-system").Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{a, b} {
		eventually(t, 10*time.Minute, id+" to be gone", func() (bool, string) {
			code, _ := e.request(http.MethodGet, base+"/vms/"+id, nil, nil)
			return code == http.StatusNotFound, fmt.Sprint(code)
		})
	}
	eventually(t, 5*time.Minute, "only the volume not asked for to stay", func() (bool, string) {
		left := ours()
		_, ok := left[kept.Name]
		return len(left) == 1 && ok && left[kept.Name].VMID == "", fmt.Sprint(left)
	})
	for _, v := range []volume{snapped, other} {
		if _, err := e.get(t, gvrDV, vmNamespace, v.ID+"-volume"); err == nil {
			t.Errorf("the disk of %s is still in the cluster", v.Name)
		}
	}
	e.call(t, http.MethodGet, base+"/snapshots/"+snap.Data.ID, nil, &snap)
	if snap.Data.Status != "Ready" {
		t.Errorf("the snapshot of a volume deleted with its VM: %q", snap.Data.Status)
	}
	var rootKept struct {
		Data struct {
			Status, VMID, VMName string
		} `json:"data"`
	}
	e.call(t, http.MethodGet, base+"/snapshots/"+root.Data.ID, nil, &rootKept)
	if rootKept.Data.Status != "Ready" || rootKept.Data.VMID != "" || rootKept.Data.VMName != prefix+"-a" {
		t.Errorf("the root disk snapshot of a deleted VM: %+v", rootKept.Data)
	}

	// The root disk snapshot is still whole: a volume made of it, after its VM and disk are gone, holds the mark.
	restored := prefix + "-restored"
	e.mustCall(t, http.MethodPost, base+"/volumes", map[string]any{"name": restored, "snapshotId": root.Data.ID}, http.StatusCreated, nil)
	eventually(t, 10*time.Minute, restored+" to be made", func() (bool, string) {
		v := ours()[restored]
		return v.Status == "Available", v.Status
	})

	// The volume not asked for keeps what was written on it.
	d := makeVM(prefix + "-d")
	e.waitRunning(t, project, d)
	e.mustCall(t, http.MethodPost, base+"/volumes/"+kept.ID+"/attach", map[string]string{"vmId": d}, http.StatusNoContent, nil)
	eventually(t, 5*time.Minute, kept.Name+" on "+d, func() (bool, string) {
		v := ours()[kept.Name]
		kept = v
		return v.Status == "InUse" && v.DevicePath != "", v.Status
	})
	c = e.openConsole(t, project, d)
	c.login()
	if rc, out := c.value(fmt.Sprintf("sudo dd if=%s bs=%d count=1 2>/dev/null", c.guestDisk(kept.DevicePath), len(mark)), time.Minute); rc != 0 || out != mark {
		t.Fatalf("the mark on the kept volume: %d %q", rc, out)
	}
	restoredID := ours()[restored].ID
	e.mustCall(t, http.MethodPost, base+"/volumes/"+restoredID+"/attach", map[string]string{"vmId": d}, http.StatusNoContent, nil)
	var copied volume
	eventually(t, 5*time.Minute, restored+" on "+d, func() (bool, string) {
		copied = ours()[restored]
		return copied.Status == "InUse" && copied.DevicePath != "", copied.Status
	})
	// CirrOS keeps its root file system on the disk's first partition.
	if rc, out := c.fileOn(c.guestDisk(copied.DevicePath)+"1", "/fjord-root-mark"); rc != 0 || out != rootMark {
		t.Fatalf("the root mark in a volume made of the snapshot of a deleted VM's root disk: %d %q", rc, out)
	}
	e.mustCall(t, http.MethodDelete, base+"/vms/"+d, nil, http.StatusAccepted, nil)
	e.deleteVM(t, project, d)
}
