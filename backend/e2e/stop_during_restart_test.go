//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// TestStopDuringRestart turns a VM off while it is being restarted: right after the restart was asked for, and once its
// instance has ended, which is when KubeVirt has only the start left to do. It has to stay off. One that is started again
// right after its stop has to run.
func TestStopDuringRestart(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	id := e.createVM(t, project, fmt.Sprintf("restop%d", time.Now().Unix()%100000), e.someSubnet(t, project, "public"))
	path := "/projects/" + project + "/vms/" + id
	do := func(action string) {
		t.Helper()
		e.mustCall(t, http.MethodPost, path+"/"+action, nil, http.StatusAccepted, nil)
	}
	instance := func() (uid types.UID, phase string) {
		t.Helper()
		vmi, err := e.get(t, gvrVMI, vmNamespace, id)
		if apierrors.IsNotFound(err) {
			return "", "gone"
		}
		if err != nil {
			t.Fatal(err)
		}
		phase, _, _ = unstructured.NestedString(vmi.Object, "status", "phase")
		return vmi.GetUID(), phase
	}
	// restart asks for one of the running VM and, with ended, waits until its instance has ended or is gone.
	restart := func(ended bool) {
		t.Helper()
		e.waitRunning(t, project, id)
		first, phase := instance()
		do("restart")
		for asked := time.Now(); ended && phase != "Succeeded" && phase != "Failed" && phase != "gone"; time.Sleep(200 * time.Millisecond) {
			var now types.UID
			if now, phase = instance(); now != "" && now != first {
				t.Fatalf("a new instance was there before the old one was seen to end: nothing was tested")
			}
			if time.Since(asked) > 3*time.Minute {
				t.Fatalf("the instance is still %s 3 minutes after the restart", phase)
			}
		}
		t.Logf("restarted, the instance is %s", phase)
	}

	for _, c := range []struct {
		action string
		ended  bool
	}{{"stop", false}, {"stop", true}, {"force-stop", true}} {
		what := fmt.Sprintf("%s with the instance ended %v", c.action, c.ended)
		restart(c.ended)
		do(c.action)
		eventually(t, 3*time.Minute, "the VM to be Stopped after "+what, func() (bool, string) {
			s := e.vm(t, project, id).RuntimeStatus
			return s == "Stopped", s
		})
		// KubeVirt has turned it on again after 9 seconds.
		for since := time.Now(); time.Since(since) < 45*time.Second; time.Sleep(3 * time.Second) {
			vm, err := e.get(t, gvrVM, vmNamespace, id)
			if err != nil {
				t.Fatal(err)
			}
			strategy, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy")
			if _, phase := instance(); strategy != "Halted" || phase != "gone" {
				t.Fatalf("%s: %s after it was Stopped the run strategy is %s and the instance %s", what, time.Since(since).Round(time.Second), strategy, phase)
			}
		}
		t.Logf("%s: it stayed off", what)
		do("start")
	}

	restart(true)
	old, _ := instance()
	do("stop")
	do("start")
	eventually(t, 5*time.Minute, "the VM to run after a stop and a start", func() (bool, string) {
		uid, phase := instance()
		return phase == "Running" && uid != old, phase
	})
	time.Sleep(30 * time.Second)
	if uid, phase := instance(); phase != "Running" || uid == old {
		t.Errorf("started right after a stop: the instance is %s", phase)
	}
}
