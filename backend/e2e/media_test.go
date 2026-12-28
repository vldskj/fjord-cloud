//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestANewVMHasAnEmptyDrive is the first check of a cluster: a new VM is made with its empty CD-ROM drive, runs, and
// asks for no restart. Were hotplugged volumes off in KubeVirt, the VM would not be taken.
func TestANewVMHasAnEmptyDrive(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	name := "e2e-media-drive-" + strconv.FormatInt(time.Now().Unix()%100000, 10)
	id := project + "-" + name
	// The subnet is asked for first: its cleanup then runs after the VM's, which must be gone before it.
	subnet := e.someSubnet(t, project, "public")
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	// CirrOS takes no account settings; its own login works.
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": "platform-cirros", "machineTypeId": "small", "subnetId": subnet,
		"cloudInit": map[string]string{},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)
	var resp struct {
		Data struct {
			Media *struct {
				Drive  bool
				Status string
			} `json:"media"`
		} `json:"data"`
	}
	e.call(t, http.MethodGet, "/projects/"+project+"/vms/"+id, nil, &resp)
	if m := resp.Data.Media; m == nil || !m.Drive || m.Status != "Empty" {
		t.Fatalf("drive %+v", m)
	}
	vm, err := e.get(t, gvrVM, vmNamespace, id)
	if err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
	for _, c := range conditions {
		if m, _ := c.(map[string]any); m["type"] == "RestartRequired" && m["status"] == "True" {
			t.Fatalf("a new VM asks for a restart: %v", m)
		}
	}
}

// TestISOInARunningVMsDrive puts the small Alpine ISO in a running VM's own drive, swaps it for a new copy and takes it
// out, all while the VM runs and without the VM asking for a restart. The guest sees the disc come and go, and each
// copy the drive no longer holds is removed. One ISO copy at a time.
func TestISOInARunningVMsDrive(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	suffix := strconv.FormatInt(time.Now().Unix()%100000, 10)
	base := "/projects/" + project
	isoID := e.importAlpineISO(t, project, "media-"+suffix)
	name := "e2e-media-" + suffix
	id := project + "-" + name
	// The subnet is asked for first: its cleanup then runs after the VM's, which must be gone before it.
	subnet := e.someSubnet(t, project, "public")
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	// CirrOS takes no account settings; its own login works.
	e.mustCall(t, http.MethodPost, base+"/vms", map[string]any{
		"name": name, "imageId": "platform-cirros", "machineTypeId": "small", "subnetId": subnet,
		"cloudInit": map[string]string{},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)

	type media struct {
		Drive           bool
		ImageID         string
		Status, Message string
	}
	read := func() media {
		var resp struct {
			Data struct {
				Media *media `json:"media"`
			} `json:"data"`
		}
		e.call(t, http.MethodGet, base+"/vms/"+id, nil, &resp)
		if resp.Data.Media == nil {
			return media{Status: "unread"}
		}
		return *resp.Data.Media
	}
	waitMedia := func(want string) {
		t.Helper()
		eventually(t, 10*time.Minute, "the drive to be "+want, func() (bool, string) {
			m := read()
			if m.Status == "Failed" {
				t.Fatalf("drive failed: %s", m.Message)
			}
			return m.Status == want, fmt.Sprintf("%+v", m)
		})
	}
	noRestart := func(when string) {
		t.Helper()
		vm, err := e.get(t, gvrVM, vmNamespace, id)
		if err != nil {
			t.Fatal(err)
		}
		conditions, _, _ := unstructured.NestedSlice(vm.Object, "status", "conditions")
		for _, c := range conditions {
			if m, _ := c.(map[string]any); m["type"] == "RestartRequired" && m["status"] == "True" {
				t.Fatalf("%s: the VM asks for a restart: %v", when, m)
			}
		}
	}
	copyGone := func(generation int) {
		t.Helper()
		name := fmt.Sprintf("%s-cdrom-media-%d", id, generation)
		eventually(t, 5*time.Minute, name+" to be removed", func() (bool, string) {
			read() // reading the VM removes old copies
			_, dvErr := e.get(t, gvrDV, vmNamespace, name)
			_, pvcErr := e.get(t, gvrPVC, vmNamespace, name)
			return dvErr != nil && pvcErr != nil, fmt.Sprintf("dv %v, pvc %v", dvErr, pvcErr)
		})
	}
	// copiesLeft names the VM's ISO copies in the cluster, DataVolumes and claims, but the one numbered inDrive.
	copiesLeft := func(inDrive int) []string {
		t.Helper()
		var left []string
		for _, gvr := range []schema.GroupVersionResource{gvrDV, gvrPVC} {
			list, err := e.kube.Resource(gvr).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("list %s: %v", gvr.Resource, err)
			}
			for _, item := range list.Items {
				if strings.HasPrefix(item.GetName(), id+"-cdrom-media-") && item.GetName() != fmt.Sprintf("%s-cdrom-media-%d", id, inDrive) {
					left = append(left, gvr.Resource+"/"+item.GetName())
				}
			}
		}
		return left
	}
	noCopiesLeft := func(when string, inDrive int) {
		t.Helper()
		eventually(t, 5*time.Minute, when+": no other ISO copy", func() (bool, string) {
			read()
			left := copiesLeft(inDrive)
			return len(left) == 0, fmt.Sprint(left)
		})
	}

	if m := read(); !m.Drive || m.Status != "Empty" {
		t.Fatalf("a new VM's drive: %+v", m)
	}
	noRestart("made")
	c := e.openConsole(t, project, id)
	c.login()
	// disc says what the guest reads from its drive: "empty" when nothing can be read, otherwise the ISO 9660 volume
	// descriptor's identifier, CD001 for an ISO. The size the kernel tells is no help: it is 0x1fffff both before a
	// disc is read and when there is none (drivers/scsi/sr.c).
	disc := func() string {
		if rc, _ := c.value("sudo dd if=/dev/sr0 of=/dev/null bs=2048 count=1 2>/dev/null", 30*time.Second); rc != 0 {
			return "empty"
		}
		_, id := c.value("sudo dd if=/dev/sr0 bs=1 skip=32769 count=5 2>/dev/null", 30*time.Second)
		return id
	}
	if got := disc(); got != "empty" {
		t.Fatalf("the empty drive in the guest: %q", got)
	}

	e.mustCall(t, http.MethodPut, base+"/vms/"+id+"/cdrom", map[string]string{"imageId": isoID}, http.StatusAccepted, nil)
	waitMedia("Inserted")
	// Whether CDI carries the copy's marks over to its claim decides what is done with a claim left without its
	// DataVolume: the line says, for the turn's notes.
	marks := func(gvr schema.GroupVersionResource) map[string]string {
		obj, err := e.get(t, gvr, vmNamespace, id+"-cdrom-media-1")
		if err != nil {
			return map[string]string{"error": err.Error()}
		}
		out := map[string]string{}
		for k, v := range obj.GetAnnotations() {
			if strings.HasPrefix(k, "fjord-cloud.io/") {
				out[k] = v
			}
		}
		return out
	}
	t.Logf("copy marks: datavolume %v; claim %v", marks(gvrDV), marks(gvrPVC))
	eventually(t, 2*time.Minute, "the guest to see the disc", func() (bool, string) {
		got := disc()
		return got == "CD001", got
	})
	noRestart("inserted")

	e.mustCall(t, http.MethodPut, base+"/vms/"+id+"/cdrom", map[string]string{"imageId": isoID}, http.StatusAccepted, nil)
	waitMedia("Inserted")
	copyGone(1)
	noCopiesLeft("swapped", 2)
	noRestart("swapped")

	e.mustCall(t, http.MethodDelete, base+"/vms/"+id+"/cdrom", nil, http.StatusAccepted, nil)
	waitMedia("Empty")
	copyGone(2)
	noCopiesLeft("ejected", 0)
	eventually(t, 2*time.Minute, "the guest to see the drive empty", func() (bool, string) {
		got := disc()
		return got == "empty", got
	})
	noRestart("ejected")

	// An ISO in a drive cannot be deleted; with it in, the VM's delete takes the copy too.
	e.mustCall(t, http.MethodPut, base+"/vms/"+id+"/cdrom", map[string]string{"imageId": isoID}, http.StatusAccepted, nil)
	waitMedia("Inserted")
	e.mustCall(t, http.MethodDelete, base+"/images/"+isoID, nil, http.StatusConflict, nil)
	e.deleteVM(t, project, id)
	eventually(t, 5*time.Minute, "the VM to be gone", func() (bool, string) {
		code, _ := e.request(http.MethodGet, base+"/vms/"+id, nil, nil)
		return code == http.StatusNotFound, fmt.Sprint(code)
	})
	for generation := 1; generation <= 3; generation++ {
		if _, err := e.get(t, gvrDV, vmNamespace, fmt.Sprintf("%s-cdrom-media-%d", id, generation)); err == nil {
			t.Errorf("copy %d outlived the VM", generation)
		}
	}
}
