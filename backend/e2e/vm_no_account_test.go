//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestVMWithNoAccountBoots: a VM made with the login fields left empty, as the screen sends them, gets user data
// that leaves the image's accounts and password login alone (users: [], ssh_pwauth: null), and boots to a login
// prompt.
func TestVMWithNoAccountBoots(t *testing.T) {
	e := newEnv(t)
	const project, image = "data", "data-ubuntu-22"
	name := fmt.Sprintf("e2e-noaccount-%d", time.Now().Unix()%100000)
	id := project + "-" + name
	// The subnet first: cleanups run last first, and a subnet is deleted only once the VM on it is gone.
	subnet := e.someSubnet(t, project, "public")
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": "medium", "subnetId": subnet, "cloudInit": map[string]string{},
	}, http.StatusCreated, nil)

	all, err := e.kube.Resource(gvrSecret).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var userData string
	for _, s := range all.Items {
		if strings.HasPrefix(s.GetName(), id+"-first-boot-") {
			encoded, _, _ := unstructured.NestedString(s.Object, "data", "userdata")
			raw, _ := base64.StdEncoding.DecodeString(encoded)
			userData = string(raw)
		}
	}
	if !strings.Contains(userData, "users: []") || !strings.Contains(userData, "ssh_pwauth: null") {
		t.Errorf("first boot data:\n%s", userData)
	}

	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		c.send("\n")
		if c.waitFor(10*time.Second, "login:") != "" {
			return
		}
	}
	t.Fatal("the VM never showed a login prompt")
}

// TestVMFromAnImageKeepsItsLoginAndMounts: an image made from a VM with an account, made into a VM with the login fields
// left empty and a new volume to mount, logs in with that account's password and has the volume formatted and mounted.
func TestVMFromAnImageKeepsItsLoginAndMounts(t *testing.T) {
	e := newEnv(t)
	const project, base = "data", "data-ubuntu-22"
	n := time.Now().Unix() % 100000
	password := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	subnet := e.someSubnet(t, project, "public")

	// The VM the image is made from, with an account; stopped, so that its root disk can be snapshotted.
	source := fmt.Sprintf("e2e-imgsrc-%d", n)
	sourceID := project + "-" + source
	t.Cleanup(func() { e.deleteVM(t, project, sourceID) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": source, "imageId": base, "machineTypeId": "medium", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "ops", "password": password},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, sourceID)
	c := e.openConsole(t, project, sourceID)
	c.loginAs("ops", password)
	if rc, out := c.run("cloud-init status --wait --long", 10*time.Minute); rc != 0 && rc != 2 {
		t.Fatalf("cloud-init: exit %d\n%s", rc, out)
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+sourceID+"/stop", nil, http.StatusAccepted, nil)
	var image struct {
		Data struct {
			ID, Status       string
			SourceSnapshotID string `json:"sourceSnapshotId"`
		} `json:"data"`
		Error struct{ Code, Message string } `json:"error"`
	}
	imageName := fmt.Sprintf("e2e-img-%d", n)
	// A VM shows as stopped a few seconds before its VMI is gone; its root disk is in use until then.
	for start := time.Now(); ; time.Sleep(3 * time.Second) {
		image.Error.Code = ""
		code := e.call(t, http.MethodPost, "/projects/"+project+"/images", map[string]any{
			"name": imageName, "osType": "linux", "source": "vm", "vmId": sourceID,
		}, &image)
		if code == http.StatusCreated || code == http.StatusAccepted {
			break
		}
		if code != http.StatusConflict || time.Since(start) > 5*time.Minute {
			t.Fatalf("image of %s: %d %s %s", sourceID, code, image.Error.Code, image.Error.Message)
		}
	}
	// The snapshot an image of a VM is made from stays as the person's own; it goes after the image (cleanups run
	// last first), as it cannot while the image fills from it.
	if image.Data.SourceSnapshotID == "" {
		t.Fatalf("image %s names no snapshot", image.Data.ID)
	}
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/snapshots/"+image.Data.SourceSnapshotID) })
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/images/"+image.Data.ID) })
	// There is no route for one image: it is found by ID in the project's list.
	eventually(t, 20*time.Minute, "the image to be ready", func() (bool, string) {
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
	e.deleteVM(t, project, sourceID) // at most two VMs at once

	// Made from it with the login fields left empty, as the screen sends them, and a new volume to mount.
	name := fmt.Sprintf("e2e-fromimg-%d", n)
	id, volume := project+"-"+name, name+"-data"
	t.Cleanup(func() {
		e.deleteVM(t, project, id)
		var volumes struct {
			Data []struct{ ID, Name string } `json:"data"`
		}
		e.call(t, http.MethodGet, "/projects/"+project+"/volumes", nil, &volumes)
		for _, v := range volumes.Data {
			if v.Name == volume {
				e.deleteUntilGone(t, "/projects/"+project+"/volumes/"+v.ID)
			}
		}
	})
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image.Data.ID, "machineTypeId": "medium", "subnetId": subnet, "cloudInit": map[string]string{},
		"volumes": []map[string]any{{"name": volume, "sizeGiB": 1}}, "mountVolumes": true,
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)
	c = e.openConsole(t, project, id)
	c.loginAs("ops", password) // the image's account, not locked by the first boot
	if rc, out := c.run("cloud-init status --wait --long", 10*time.Minute); rc != 0 && rc != 2 {
		t.Fatalf("cloud-init: exit %d\n%s", rc, out)
	}
	if rc, out := c.run("findmnt -n -o FSTYPE /mnt/"+volume, 20*time.Second); rc != 0 || !strings.Contains(out, "ext4") {
		t.Fatalf("/mnt/%s is not an ext4 mount: exit %d\n%s", volume, rc, out)
	}
}
