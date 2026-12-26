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
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": "medium", "subnetId": e.someSubnet(t, project, "public"), "cloudInit": map[string]string{},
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
