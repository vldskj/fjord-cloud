package kubevirt

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func consoleObject(apiVersion, name string, object *unstructured.Unstructured) *unstructured.Unstructured {
	object.SetAPIVersion(apiVersion)
	object.SetName(name)
	object.SetNamespace("fjord-vms")
	return object
}

// consoleCluster holds a VM in printable status with its instance in vmiPhase, a finished root disk and a CD-ROM whose
// copy failed. Events and claims never answer: the console check must not wait for them.
func consoleCluster(t *testing.T, printable, vmiPhase string) *StatusReader {
	t.Helper()
	vm := testVirtualMachine()
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(),
		consoleObject("kubevirt.io/v1", vm.ID, objectWithStatus("VirtualMachine", printable, "")),
		consoleObject("kubevirt.io/v1", vm.ID, objectWithStatus("VirtualMachineInstance", "", vmiPhase)),
		consoleObject("cdi.kubevirt.io/v1beta1", RootDiskName(vm.ID, vm.RootDiskGeneration), objectWithStatus("DataVolume", "", "Succeeded")),
		consoleObject("cdi.kubevirt.io/v1beta1", CDROMName(vm.ID, 0), objectWithStatus("DataVolume", "", "Failed")),
	)
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	hang := func(k8stesting.Action) (bool, runtime.Object, error) { <-stuck; return false, nil, nil }
	client.PrependReactor("*", "events", hang)
	client.PrependReactor("*", "persistentvolumeclaims", hang)
	return NewStatusReader("fjord-vms", "kv", client)
}

func consoleOpenWithin(t *testing.T, reader *StatusReader) bool {
	t.Helper()
	type answer struct {
		open bool
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		open, err := reader.VirtualMachineConsoleOpen(context.Background(), testVirtualMachine())
		done <- answer{open, err}
	}()
	select {
	case a := <-done:
		if a.err != nil {
			t.Fatalf("console check: %v", a.err)
		}
		return a.open
	case <-time.After(20 * time.Second):
		t.Fatal("the console check waited for events or claims")
		return false
	}
}

// A running VM's console opens at once, though its events and claims do not answer and its CD-ROM copy failed, which
// fails the VM on its page.
func TestConsoleOpenReadsOnlyWhatTheStatusNeeds(t *testing.T) {
	if !consoleOpenWithin(t, consoleCluster(t, "Running", "Running")) {
		t.Error("a running VM's console is closed")
	}
}

func TestConsoleOpenTellsStoppingBeforeAndAfterBoot(t *testing.T) {
	if !consoleOpenWithin(t, consoleCluster(t, "Stopping", "Running")) {
		t.Error("a stopping VM whose guest runs has no console")
	}
	if consoleOpenWithin(t, consoleCluster(t, "Stopping", "Scheduling")) {
		t.Error("a VM stopped before it booted offers a console")
	}
	if consoleOpenWithin(t, consoleCluster(t, "Paused", "Running")) {
		t.Error("a paused VM offers a console")
	}
}
