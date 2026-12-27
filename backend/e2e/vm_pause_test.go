//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// These tests pause and stop one CirrOS VM each. They do not make disk errors: the storage is shared, and the reason
// of a pause on one is covered by the unit tests.

type vmRuntime struct {
	RuntimeStatus    string `json:"runtimeStatus"`
	PauseReason      string `json:"pauseReason"`
	ConsoleAvailable bool   `json:"consoleAvailable"`
}

func (e *env) runtime(t *testing.T, project, id string) vmRuntime {
	t.Helper()
	var resp struct {
		Data vmRuntime `json:"data"`
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms/"+id, nil, http.StatusOK, &resp)
	return resp.Data
}

// consoleOffered is what the console capability route answers for a VM.
func (e *env) consoleOffered(t *testing.T, project, id string) bool {
	t.Helper()
	var resp struct {
		Data struct {
			Available bool `json:"available"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms/"+id+"/console", nil, http.StatusOK, &resp)
	return resp.Data.Available
}

// pauseInCluster pauses a VM's instance the way virtctl pause does, outside the API: Fjord has no pause.
func pauseInCluster(t *testing.T, id string) {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatalf("kubernetes client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	url := fmt.Sprintf("%s/apis/subresources.kubevirt.io/v1/namespaces/%s/virtualmachineinstances/%s/pause", cfg.Host, vmNamespace, id)
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewBufferString("{}"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("pause %s: %v", id, err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("pause %s: %d %s", id, response.StatusCode, body)
	}
}

// TestPausedVMShowsWhyAndStops (나): a VM paused in the cluster shows as Paused, paused in the cluster, with no console
// or restart. Stopped, it is Stopping while KubeVirt waits for the guest that cannot answer, and then off.
func TestPausedVMShowsWhyAndStops(t *testing.T) {
	e := newEnv(t)
	const project = "data"
	n := time.Now().Unix() % 100000
	id := e.createVM(t, project, fmt.Sprintf("e2e-pause-%d", n), e.someSubnet(t, project, "public"))
	vmPath := "/projects/" + project + "/vms/" + id
	e.waitRunning(t, project, id)

	pauseInCluster(t, id)
	eventually(t, time.Minute, "the VM to show as paused", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Paused", vm.RuntimeStatus
	})
	if vm := e.runtime(t, project, id); vm.PauseReason != "User" || vm.ConsoleAvailable {
		t.Errorf("paused VM: reason %q, console %t; want User and no console", vm.PauseReason, vm.ConsoleAvailable)
	}
	if e.consoleOffered(t, project, id) {
		t.Error("the console route offers a paused VM's console")
	}
	var refused struct {
		Error struct{ Code string } `json:"error"`
	}
	if code := e.call(t, http.MethodPost, vmPath+"/restart", nil, &refused); code != http.StatusConflict || refused.Error.Code != "VM_NOT_RUNNING" {
		t.Errorf("restart of a paused VM: %d %s, want 409 VM_NOT_RUNNING", code, refused.Error.Code)
	}

	asked := time.Now()
	e.mustCall(t, http.MethodPost, vmPath+"/stop", nil, http.StatusAccepted, nil)
	sawStopping := false
	eventually(t, 3*time.Minute, "the paused VM to stop", func() (bool, string) {
		vm := e.runtime(t, project, id)
		sawStopping = sawStopping || vm.RuntimeStatus == "Stopping"
		return vm.RuntimeStatus == "Stopped", vm.RuntimeStatus
	})
	t.Logf("stopped %s after the stop; Stopping seen: %t", time.Since(asked).Round(time.Second), sawStopping)
	if !sawStopping {
		t.Error("the paused VM never showed as Stopping while KubeVirt waited for its guest")
	}
}

// TestStoppingVMIsForcedOff (가): a VM whose guest does not answer the shutdown signal stays Stopping, with its
// console, and a force stop powers it off. CirrOS is registered as a Windows image, which gives its VMs an hour to shut
// down (applyFirmware), so a VM still on 40 seconds after the stop shows that only the force stop ends it. Its guest is
// held still by a pause, as nothing else here makes a guest ignore the ACPI power button for sure; it need not boot.
func TestStoppingVMIsForcedOff(t *testing.T) {
	e := newEnv(t)
	const project = "data"
	n := time.Now().Unix() % 100000
	var image struct {
		Data  struct{ ID string }            `json:"data"`
		Error struct{ Code, Message string } `json:"error"`
	}
	code := e.call(t, http.MethodPost, "/projects/"+project+"/images", map[string]any{
		"name": fmt.Sprintf("e2e-cirros-as-windows-%d", n), "osType": "windows", "source": "url",
		"sourceUrl": "https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img",
	}, &image)
	if code != http.StatusCreated && code != http.StatusAccepted {
		t.Fatalf("register CirrOS as Windows: %d %s %s", code, image.Error.Code, image.Error.Message)
	}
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

	name := fmt.Sprintf("e2e-forceoff-%d", n)
	id := project + "-" + name
	vmPath := "/projects/" + project + "/vms/" + id
	// The subnet first: cleanups run last first, and a subnet is deleted only once the VM on it is gone.
	subnet := e.someSubnet(t, project, "public")
	// Registered after the image's cleanup, so it runs first: the image goes once no VM uses it.
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image.Data.ID, "machineTypeId": "small", "subnetId": subnet,
		"cloudInit": map[string]string{"username": "cirros", "password": "gocubsgo"},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)
	if grace := e.gracePeriod(t, id); grace != 3600 {
		t.Fatalf("the VM has %d seconds to shut down, want Windows' 3600", grace)
	}
	// How far CirrOS boots with Windows' Hyper-V settings is only logged: the test does not need its guest.
	time.Sleep(30 * time.Second)
	var bootLog struct {
		Data struct{ Log string } `json:"data"`
	}
	e.call(t, http.MethodGet, vmPath+"/console/log", nil, &bootLog)
	t.Logf("boot log reaches a login prompt: %t (%d bytes)", strings.Contains(bootLog.Data.Log, "login:"), len(bootLog.Data.Log))

	pauseInCluster(t, id)
	eventually(t, time.Minute, "the VM to show as paused", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Paused", vm.RuntimeStatus
	})
	e.mustCall(t, http.MethodPost, vmPath+"/stop", nil, http.StatusAccepted, nil)
	eventually(t, 20*time.Second, "the VM to show as stopping", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Stopping", vm.RuntimeStatus
	})
	if !e.consoleOffered(t, project, id) {
		t.Error("the console route does not offer a stopping VM's console")
	}
	time.Sleep(40 * time.Second)
	if vm := e.runtime(t, project, id); vm.RuntimeStatus != "Stopping" {
		t.Fatalf("40 seconds after the stop the VM is %s; it should wait an hour for its guest", vm.RuntimeStatus)
	}
	if _, err := e.get(t, gvrVMI, vmNamespace, id); err != nil {
		t.Fatalf("40 seconds after the stop the VM's instance is gone already: %v", err)
	}

	forced := time.Now()
	e.mustCall(t, http.MethodPost, vmPath+"/force-stop", nil, http.StatusAccepted, nil)
	for {
		_, err := e.get(t, gvrVMI, vmNamespace, id)
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Since(forced) > 20*time.Second {
			t.Fatalf("the VM's instance is still there 20 seconds after the force stop (%v)", err)
		}
		time.Sleep(time.Second)
	}
	t.Logf("instance gone %s after the force stop", time.Since(forced).Round(time.Second))
	eventually(t, time.Minute, "the forced VM to show as stopped", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Stopped", vm.RuntimeStatus
	})
}

// gracePeriod is how long KubeVirt gives a VM's guest to shut down.
func (e *env) gracePeriod(t *testing.T, id string) int64 {
	t.Helper()
	vmi, err := e.get(t, gvrVMI, vmNamespace, id)
	if err != nil {
		t.Fatalf("read instance %s: %v", id, err)
	}
	grace, _, _ := unstructured.NestedInt64(vmi.Object, "spec", "terminationGracePeriodSeconds")
	return grace
}
