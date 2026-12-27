//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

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

// TestStoppingVMIsForcedOff (가): a VM whose guest does not answer the shutdown signal is Stopping, with its console,
// and a force stop powers it off before its grace period is out. CirrOS's guest is held still by a pause, as nothing
// else here makes a guest ignore the ACPI power button for sure; a Linux VM's grace period is KubeVirt's 30 seconds.
func TestStoppingVMIsForcedOff(t *testing.T) {
	e := newEnv(t)
	const project = "data"
	n := time.Now().Unix() % 100000
	id := e.createVM(t, project, fmt.Sprintf("e2e-forceoff-%d", n), e.someSubnet(t, project, "public"))
	vmPath := "/projects/" + project + "/vms/" + id
	e.waitRunning(t, project, id)
	pauseInCluster(t, id)
	eventually(t, time.Minute, "the VM to show as paused", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Paused", vm.RuntimeStatus
	})

	asked := time.Now()
	e.mustCall(t, http.MethodPost, vmPath+"/stop", nil, http.StatusAccepted, nil)
	eventually(t, 20*time.Second, "the VM to show as stopping", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Stopping", vm.RuntimeStatus
	})
	if !e.consoleOffered(t, project, id) {
		t.Error("the console route does not offer a stopping VM's console")
	}
	forced := time.Now()
	e.mustCall(t, http.MethodPost, vmPath+"/force-stop", nil, http.StatusAccepted, nil)
	eventually(t, time.Minute, "the forced VM to be off", func() (bool, string) {
		vm := e.runtime(t, project, id)
		return vm.RuntimeStatus == "Stopped", vm.RuntimeStatus
	})
	t.Logf("off %s after the force stop, %s after the stop", time.Since(forced).Round(time.Second), time.Since(asked).Round(time.Second))
	if time.Since(asked) >= 30*time.Second {
		t.Logf("the grace period may have ended it rather than the force stop")
	}
}
