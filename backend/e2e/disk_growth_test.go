//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// These tests make a disk larger than the snapshot it comes from and check the size the guest sees. Neither the
// storage driver nor CDI grows the disk image in the volume; the guest sees the larger size only if KubeVirt grows the
// image file when the VM starts or while it runs. Each runs one CirrOS VM and one copy at a time and cleans up after
// itself. They are skipped while the cluster does not let disks grow.

// requireVolumeGrowth skips a test on a cluster whose storage class does not let disks grow, or, for a test that
// takes snapshots, cannot take them. It reads the class itself too: the API says disks do not grow also when it could
// not read the class, and that must fail, not skip.
func (e *env) requireVolumeGrowth(t *testing.T, snapshots bool) {
	t.Helper()
	var health struct {
		VolumeGrowth bool `json:"volumeGrowth"`
		Snapshots    bool `json:"snapshots"`
	}
	e.mustCall(t, http.MethodGet, "/health", nil, http.StatusOK, &health)
	if class, allowed := e.vmStorageClass(t); allowed && !health.VolumeGrowth {
		t.Fatalf("storage class %s lets disks grow, but the API says they do not", class)
	}
	if !health.VolumeGrowth {
		t.Skip("the cluster does not let disks grow")
	}
	if snapshots && !health.Snapshots {
		t.Skip("the cluster does not take snapshots")
	}
}

// vmStorageClass reads the storage class VM disks are made on, from a claim in the VM namespace, and whether it lets
// disks grow. Without a claim to read it from, it says nothing.
func (e *env) vmStorageClass(t *testing.T) (string, bool) {
	t.Helper()
	claims, err := e.kube.Resource(gvrPVC).Namespace(vmNamespace).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	for _, pvc := range claims.Items {
		class, _, _ := unstructured.NestedString(pvc.Object, "spec", "storageClassName")
		if class == "" {
			continue
		}
		sc, err := e.kube.Resource(gvrStorageClass).Get(t.Context(), class, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read storage class %s: %v", class, err)
		}
		allowed, _, _ := unstructured.NestedBool(sc.Object, "allowVolumeExpansion")
		return class, allowed
	}
	return "", false
}

var gvrStorageClass = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}

// grewTo fails unless the guest sees more than before and at least 90% of want: the claim holds the size less some
// room for its file system, and a disk made larger than asked must still be seen to grow.
func grewTo(t *testing.T, what string, before, got, want int64) {
	t.Helper()
	if !grownTo(before, got, want) {
		t.Fatalf("%s: the guest sees %d bytes, %d before; want more than before and at least 90%% of %d", what, got, before, want)
	}
}

func grownTo(before, got, want int64) bool { return got > before && got >= want*9/10 }

type vmState struct {
	RuntimeStatus   string `json:"runtimeStatus"`
	RootDiskBytes   int64  `json:"rootDiskBytes"`
	RootDiskGrowing bool   `json:"rootDiskGrowing"`
	RevertingTo     string `json:"revertingTo"`
	RevertError     string `json:"revertError"`
}

func (e *env) vm(t *testing.T, project, id string) vmState {
	t.Helper()
	var resp struct {
		Data vmState `json:"data"`
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms/"+id, nil, http.StatusOK, &resp)
	return resp.Data
}

func (e *env) stopVM(t *testing.T, project, id string) {
	t.Helper()
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+id+"/stop", nil, http.StatusAccepted, nil)
	eventually(t, 3*time.Minute, "VM "+id+" to stop", func() (bool, string) {
		s := e.vm(t, project, id).RuntimeStatus
		return s == "Stopped", s
	})
}

func (e *env) startVM(t *testing.T, project, id string) {
	t.Helper()
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+id+"/start", nil, http.StatusAccepted, nil)
	e.waitRunning(t, project, id)
}

// snapshot takes a snapshot of a volume or a stopped VM's root disk, registers its deletion and waits until it is
// ready. Right after a stop or a detach the disk can be in use for a few seconds more: 409s are tried again.
func (e *env) snapshot(t *testing.T, project string, body map[string]any) string {
	t.Helper()
	var resp struct {
		Data  struct{ ID, Status string }    `json:"data"`
		Error struct{ Code, Message string } `json:"error"`
	}
	for start := time.Now(); ; time.Sleep(3 * time.Second) {
		resp.Error.Code, resp.Error.Message = "", ""
		code := e.call(t, http.MethodPost, "/projects/"+project+"/snapshots", body, &resp)
		if code == http.StatusCreated || code == http.StatusAccepted {
			break
		}
		if code != http.StatusConflict || time.Since(start) > 2*time.Minute {
			t.Fatalf("snapshot %v: %d %s %s", body, code, resp.Error.Code, resp.Error.Message)
		}
	}
	id := resp.Data.ID
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/snapshots/"+id) })
	eventually(t, 5*time.Minute, "snapshot "+id+" to be ready", func() (bool, string) {
		e.mustCall(t, http.MethodGet, "/projects/"+project+"/snapshots/"+id, nil, http.StatusOK, &resp)
		return resp.Data.Status == "Ready", resp.Data.Status
	})
	return id
}

// guestBytes is the size of a block device as the guest sees it. CirrOS has no lsblk; sysfs counts 512-byte sectors.
func guestBytes(t *testing.T, c *console, device string) int64 {
	t.Helper()
	rc, out := c.run("cat /sys/class/block/$(basename $(readlink -f "+device+"))/size", 20*time.Second)
	var sectors int64
	if rc != 0 {
		t.Fatalf("size of %s: exit %d\n%s", device, rc, out)
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		t.Fatalf("size of %s: no output", device)
	}
	if _, err := fmt.Sscan(lines[len(lines)-1], &sectors); err != nil || sectors == 0 {
		t.Fatalf("size of %s: %q", device, out)
	}
	return sectors * 512
}

// logCloneTypes logs how CDI filled the claims whose names start with prefix: "snapshot" when it restored the
// snapshot directly, "copy" when it copied through a pod.
func (e *env) logCloneTypes(t *testing.T, prefix string) {
	t.Helper()
	list, err := e.kube.Resource(gvrPVC).Namespace(vmNamespace).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Logf("list claims: %v", err)
		return
	}
	for _, pvc := range list.Items {
		if strings.HasPrefix(pvc.GetName(), prefix) {
			t.Logf("claim %s: cloneType %q", pvc.GetName(), pvc.GetAnnotations()["cdi.kubevirt.io/cloneType"])
		}
	}
}

// TestVolumeRevertedAfterGrowingKeepsItsSize: a volume grown after its snapshot and then reverted to that snapshot
// has the snapshot's data and the grown size inside the guest.
func TestVolumeRevertedAfterGrowingKeepsItsSize(t *testing.T) {
	e := newEnv(t)
	e.requireVolumeGrowth(t, true)
	const project = "data"
	n := time.Now().Unix() % 100000
	subnet := e.someSubnet(t, project, "public")
	vmID := e.createVM(t, project, fmt.Sprintf("e2e-growvol-%d", n), subnet)

	type volumeData struct {
		ID, VMID, DevicePath, Status, RevertingTo, RevertError string
		Growing                                                bool
	}
	var created struct {
		Data volumeData `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/volumes", map[string]any{
		"name": fmt.Sprintf("e2e-growvol-%d-data", n), "sizeGiB": 1,
	}, http.StatusCreated, &created)
	volumeID := created.Data.ID
	volumePath := "/projects/" + project + "/volumes/" + volumeID
	// readVolume reads the volume into a new value each time: fields left out of an answer, as revertingTo once a
	// revert ends, must not keep what an earlier answer said.
	readVolume := func() volumeData {
		t.Helper()
		var resp struct {
			Data volumeData `json:"data"`
		}
		e.mustCall(t, http.MethodGet, volumePath, nil, http.StatusOK, &resp)
		return resp.Data
	}
	// Registered after the VM's, so it runs first: the volume is detached before the VM goes.
	t.Cleanup(func() {
		e.request(http.MethodPost, volumePath+"/detach", map[string]any{}, nil)
		e.deleteUntilGone(t, volumePath)
	})
	e.waitRunning(t, project, vmID)
	c := e.openConsole(t, project, vmID)
	c.login()
	attach := func() string {
		t.Helper()
		eventually(t, 3*time.Minute, "the volume to attach", func() (bool, string) {
			code := e.call(t, http.MethodPost, volumePath+"/attach", map[string]any{"vmId": vmID}, nil)
			return code == http.StatusNoContent, fmt.Sprint(code)
		})
		path := readVolume().DevicePath
		if path == "" {
			t.Fatal("the attached volume has no device path")
		}
		// CirrOS makes no links under /dev/disk, so the disk is found by the serial that ends the path. The quotes split
		// the marker in the echoed command line, so only the real output matches it.
		serial := path[strings.LastIndex(path, "_")+1:]
		var out string
		for start := time.Now(); time.Since(start) < 2*time.Minute; time.Sleep(5 * time.Second) {
			_, out = c.run("for d in /sys/block/sd*; do grep -qs "+serial+" $d/device/vpd_pg80 && echo \"DI\"\"SK=/dev/${d##*/}=\"; done", 30*time.Second)
			if found := regexp.MustCompile(`DISK=(/dev/sd[a-z]+)=`).FindAllStringSubmatch(out, -1); len(found) == 1 {
				return found[0][1]
			} else if len(found) > 1 {
				t.Fatalf("more than one disk has the serial %s: %v", serial, found)
			}
		}
		t.Fatalf("no disk with the serial %s in the guest:\n%s", serial, out)
		return ""
	}
	detach := func() {
		t.Helper()
		e.mustCall(t, http.MethodPost, volumePath+"/detach", map[string]any{}, http.StatusNoContent, nil)
	}
	mark := func(device, text string) {
		t.Helper()
		if rc, out := c.run("echo "+text+" | sudo dd of="+device+" 2>/dev/null && sync", 30*time.Second); rc != 0 {
			t.Fatalf("write to %s: exit %d\n%s", device, rc, out)
		}
	}
	markOf := func(device string) string {
		t.Helper()
		_, out := c.run("sudo head -c 16 "+device+" | tr -cd 'a-z0-9-'; echo", 30*time.Second)
		return out
	}

	device := attach()
	before := guestBytes(t, c, device)
	snapshotMark := fmt.Sprintf("snap-%d", n)
	mark(device, snapshotMark)
	detach()
	snapshot := e.snapshot(t, project, map[string]any{"name": fmt.Sprintf("e2e-growvol-%d-snap", n), "volumeId": volumeID})

	e.mustCall(t, http.MethodPost, volumePath+"/grow", map[string]any{"sizeGiB": 2}, http.StatusAccepted, nil)
	eventually(t, 2*time.Minute, "the volume to grow", func() (bool, string) {
		v := readVolume()
		return !v.Growing, v.Status
	})
	device = attach()
	grown := guestBytes(t, c, device)
	grewTo(t, "the volume", before, grown, 2<<30)
	mark(device, fmt.Sprintf("late-%d", n))
	detach()

	e.mustCall(t, http.MethodPost, volumePath+"/revert", map[string]any{"snapshotId": snapshot}, http.StatusAccepted, nil)
	eventually(t, 10*time.Minute, "the revert to finish", func() (bool, string) {
		v := readVolume()
		if v.RevertError != "" {
			t.Fatalf("the revert failed: %s", v.RevertError)
		}
		return v.RevertingTo == "", v.Status
	})
	e.logCloneTypes(t, volumeID)
	device = attach()
	if got := guestBytes(t, c, device); got != grown {
		t.Errorf("after the revert the guest sees %d bytes, %d before it (%d at the snapshot)", got, grown, before)
	}
	if got := markOf(device); !strings.Contains(got, snapshotMark) {
		t.Errorf("after the revert the volume starts with %q, want the snapshot's %q", got, snapshotMark)
	}
	detach()
}

// TestRootDiskRevertedAfterGrowingKeepsItsSize: a root disk grown after its snapshot and then reverted to that
// snapshot boots, and the guest sees the grown size.
func TestRootDiskRevertedAfterGrowingKeepsItsSize(t *testing.T) {
	e := newEnv(t)
	e.requireVolumeGrowth(t, true)
	const project = "data"
	n := time.Now().Unix() % 100000
	subnet := e.someSubnet(t, project, "public")
	id := e.createVM(t, project, fmt.Sprintf("e2e-growroot-%d", n), subnet)
	vmPath := "/projects/" + project + "/vms/" + id
	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	c.login()
	before := guestBytes(t, c, "/dev/vda")
	e.stopVM(t, project, id)
	snapshot := e.snapshot(t, project, map[string]any{"name": fmt.Sprintf("e2e-growroot-%d-snap", n), "vmId": id})

	sizeGiB := int(e.vm(t, project, id).RootDiskBytes>>30) + 1
	e.mustCall(t, http.MethodPost, vmPath+"/grow-root-disk", map[string]any{"sizeGiB": sizeGiB}, http.StatusAccepted, nil)
	eventually(t, 2*time.Minute, "the root disk to grow", func() (bool, string) {
		vm := e.vm(t, project, id)
		return !vm.RootDiskGrowing, vm.RuntimeStatus
	})
	e.startVM(t, project, id)
	c = e.openConsole(t, project, id)
	c.login()
	grown := guestBytes(t, c, "/dev/vda")
	grewTo(t, "the root disk", before, grown, int64(sizeGiB)<<30)
	e.stopVM(t, project, id)

	e.mustCall(t, http.MethodPost, vmPath+"/revert", map[string]any{"snapshotId": snapshot}, http.StatusAccepted, nil)
	eventually(t, 10*time.Minute, "the revert to finish", func() (bool, string) {
		vm := e.vm(t, project, id)
		if vm.RevertError != "" {
			t.Fatalf("the revert failed: %s", vm.RevertError)
		}
		return vm.RevertingTo == "", vm.RuntimeStatus
	})
	e.logCloneTypes(t, id)
	e.startVM(t, project, id)
	c = e.openConsole(t, project, id)
	c.login()
	if got := guestBytes(t, c, "/dev/vda"); got != grown {
		t.Errorf("after the revert the guest sees %d bytes, %d before it (%d at the snapshot)", got, grown, before)
	}
}

// TestRootDiskGrowsWhileTheVMRuns: a running VM's root disk grown is seen larger by the guest without a restart, as
// KubeVirt grows the disk image of a running VM.
func TestRootDiskGrowsWhileTheVMRuns(t *testing.T) {
	e := newEnv(t)
	e.requireVolumeGrowth(t, false)
	const project = "data"
	n := time.Now().Unix() % 100000
	id := e.createVM(t, project, fmt.Sprintf("e2e-growlive-%d", n), e.someSubnet(t, project, "public"))
	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	c.login()
	before := guestBytes(t, c, "/dev/vda")
	sizeGiB := int(e.vm(t, project, id).RootDiskBytes>>30) + 1
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+id+"/grow-root-disk", map[string]any{"sizeGiB": sizeGiB}, http.StatusAccepted, nil)
	eventually(t, 2*time.Minute, "the root disk to grow", func() (bool, string) {
		vm := e.vm(t, project, id)
		return !vm.RootDiskGrowing, vm.RuntimeStatus
	})
	if s := e.vm(t, project, id).RuntimeStatus; s != "Running" {
		t.Fatalf("the VM is %s after its root disk grew", s)
	}
	var seen int64
	eventually(t, 3*time.Minute, "the guest to see the larger disk", func() (bool, string) {
		seen = guestBytes(t, c, "/dev/vda")
		return grownTo(before, seen, int64(sizeGiB)<<30), fmt.Sprint(seen)
	})
	t.Logf("the guest saw %d bytes before, %d after, without a restart", before, seen)
}

// TestLargerRootDiskFromASnapshotImage: a VM made from an image of a small VM, with a larger machine type, sees the
// larger root disk.
func TestLargerRootDiskFromASnapshotImage(t *testing.T) {
	e := newEnv(t)
	e.requireVolumeGrowth(t, true)
	const project = "data"
	n := time.Now().Unix() % 100000
	subnet := e.someSubnet(t, project, "public")
	sourceID := e.createVM(t, project, fmt.Sprintf("e2e-growimgsrc-%d", n), subnet)
	e.waitRunning(t, project, sourceID)
	c := e.openConsole(t, project, sourceID)
	c.login()
	small := guestBytes(t, c, "/dev/vda")
	e.stopVM(t, project, sourceID)

	var image struct {
		Data struct {
			ID               string
			SourceSnapshotID string `json:"sourceSnapshotId"`
		} `json:"data"`
		Error struct{ Code, Message string } `json:"error"`
	}
	for start := time.Now(); ; time.Sleep(3 * time.Second) {
		image.Error.Code = ""
		code := e.call(t, http.MethodPost, "/projects/"+project+"/images", map[string]any{
			"name": fmt.Sprintf("e2e-growimg-%d", n), "osType": "linux", "source": "vm", "vmId": sourceID,
		}, &image)
		if code == http.StatusCreated || code == http.StatusAccepted {
			break
		}
		if code != http.StatusConflict || time.Since(start) > 2*time.Minute {
			t.Fatalf("image of %s: %d %s %s", sourceID, code, image.Error.Code, image.Error.Message)
		}
	}
	if image.Data.SourceSnapshotID == "" {
		t.Fatalf("image %s names no snapshot", image.Data.ID)
	}
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/snapshots/"+image.Data.SourceSnapshotID) })
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/images/"+image.Data.ID) })
	eventually(t, 10*time.Minute, "the image to be ready", func() (bool, string) {
		var list struct {
			Data []struct{ ID, Status string } `json:"data"`
		}
		e.mustCall(t, http.MethodGet, "/projects/"+project+"/images", nil, http.StatusOK, &list)
		for _, i := range list.Data {
			if i.ID == image.Data.ID {
				return i.Status == "Ready", i.Status
			}
		}
		t.Fatalf("image %s is not in the list", image.Data.ID)
		return false, ""
	})
	e.logCloneTypes(t, "image-"+image.Data.ID)
	e.deleteVM(t, project, sourceID) // one VM at a time

	name := fmt.Sprintf("e2e-growimgvm-%d", n)
	id := project + "-" + name
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image.Data.ID, "machineTypeId": "medium", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "cirros", "password": "gocubsgo"},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)
	c = e.openConsole(t, project, id)
	c.login()
	want := e.vm(t, project, id).RootDiskBytes
	got := guestBytes(t, c, "/dev/vda")
	// The root disk claim is asked for at the machine type's size; the guest gets it less the file system overhead.
	if got <= small || got < want*9/10 {
		t.Errorf("the guest sees %d bytes; the machine type has %d, the image's VM had %d", got, want, small)
	}
}
