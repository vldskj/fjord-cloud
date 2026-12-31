package kubevirt

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// restarting is a VM as KubeVirt has it from a restart until its new instance is there: with the instance that is to end,
// or, once that has ended, with only the start still asked for.
func restarting(t *testing.T, ended bool) *unstructured.Unstructured {
	t.Helper()
	vm := vmToMove(t, `{"domain":{}}`)
	requests := []any{map[string]any{"action": "Stop", "uid": "uid-1"}, map[string]any{"action": "Start"}}
	if ended {
		requests = requests[1:]
	}
	if err := unstructured.SetNestedSlice(vm.Object, requests, "status", "stateChangeRequests"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(vm.Object, "Stopping", "status", "printableStatus"); err != nil {
		t.Fatal(err)
	}
	return vm
}

// KubeVirt turns on again a VM that is Halted and has a start asked for, which a restart leaves until the new instance is
// there. So what turns a VM off takes that away, and before it writes Halted: at no moment may the two be there together.
func TestTurningOffDuringARestart(t *testing.T) {
	ctx := context.Background()
	vm := domain.VirtualMachine{ID: "platform-web"}
	for name, off := range map[string]func(*dynamicfake.FakeDynamicClient) error{
		"stop": func(c *dynamicfake.FakeDynamicClient) error {
			return NewProvisioner("fjord-vms", "kvirt", &DynamicApplier{client: c}).StopVirtualMachine(ctx, vm)
		},
		"halt": func(c *dynamicfake.FakeDynamicClient) error { // the first half of a force stop
			return (&DynamicApplier{client: c}).HaltVirtualMachine(ctx, "fjord-vms", vm.ID)
		},
		"move": func(c *dynamicfake.FakeDynamicClient) error {
			return NewVMMover("fjord-vms", c).Restart(ctx, domain.VMMove{ID: "move-1", VMID: vm.ID, FromHost: "kvm1"}, domain.VMMoveHalt)
		},
	} {
		for _, ended := range []bool{false, true} {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), restarting(t, ended))
			look := func(when string) (halted, asked bool) {
				o, err := client.Tracker().Get(virtualMachines, "fjord-vms", vm.ID)
				if err != nil {
					t.Fatal(err)
				}
				now := o.(*unstructured.Unstructured)
				strategy, _, _ := unstructured.NestedString(now.Object, "spec", "runStrategy")
				requests, _, _ := unstructured.NestedSlice(now.Object, "status", "stateChangeRequests")
				if status := statusField(now, "printableStatus"); status != "Stopping" {
					t.Errorf("%s, %s: the rest of the status is %q", name, when, status)
				}
				if strategy == "Halted" && len(requests) > 0 {
					t.Errorf("%s, instance ended %v, %s: Halted with %v, which KubeVirt starts again", name, ended, when, requests)
				}
				return strategy == "Halted", len(requests) > 0
			}
			refused := false
			client.PrependReactor("*", "virtualmachines", func(action k8stesting.Action) (bool, runtime.Object, error) {
				look("before " + action.GetVerb())
				// KubeVirt writes to the same VM meanwhile.
				if action.GetSubresource() == "status" && !refused {
					refused = true
					return true, nil, apierrors.NewConflict(virtualMachines.GroupResource(), vm.ID, nil)
				}
				return false, nil, nil
			})
			if err := off(client); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if halted, asked := look("at the end"); !halted || asked || !refused {
				t.Errorf("%s, instance ended %v: halted %v, still asked %v, met a conflict %v", name, ended, halted, asked, refused)
			}
		}
	}
}

// A start is asked for by the run strategy, and a stop before it takes nothing from it.
func TestStartRightAfterAStop(t *testing.T) {
	ctx := context.Background()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), restarting(t, true))
	p := NewProvisioner("fjord-vms", "kvirt", &DynamicApplier{client: client})
	vm := domain.VirtualMachine{ID: "platform-web"}
	if err := p.StopVirtualMachine(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if err := p.StartVirtualMachine(ctx, vm); err != nil {
		t.Fatal(err)
	}
	now, err := client.Resource(virtualMachines).Namespace("fjord-vms").Get(ctx, vm.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strategy, _, _ := unstructured.NestedString(now.Object, "spec", "runStrategy"); strategy != "Always" {
		t.Errorf("run strategy %s", strategy)
	}
}

// The page tells of a restart from when it is asked for, while the VM still says that it runs, until the new instance is there.
func TestDetailTellsOfARestart(t *testing.T) {
	running := objectWithStatus("VirtualMachineInstance", "", "Running")
	for _, c := range []struct {
		strategy string
		requests []any
		want     bool
	}{
		{"Always", []any{map[string]any{"action": "Stop", "uid": "uid-1"}, map[string]any{"action": "Start"}}, true},
		{"Always", []any{map[string]any{"action": "Start"}}, true},
		{"Always", nil, false},
		{"Halted", []any{map[string]any{"action": "Stop", "uid": "uid-1"}}, false}, // a force stop
	} {
		vm := objectWithStatus("VirtualMachine", "Running", "")
		_ = unstructured.SetNestedField(vm.Object, c.strategy, "spec", "runStrategy")
		_ = unstructured.SetNestedSlice(vm.Object, c.requests, "status", "stateChangeRequests")
		detail := runtimeDetail(testVirtualMachine(), vm, running, objectWithStatus("DataVolume", "", "Succeeded"), nil, nil, nil)
		if detail.Restarting != c.want {
			t.Errorf("%s with %v: restarting %v", c.strategy, c.requests, detail.Restarting)
		}
	}
}
