package kubevirt

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// pausedInstance is a running VMI with KubeVirt's Paused condition of the given reason
// (kubevirt v1.9.1 pkg/virt-handler/vm.go:1196-1236).
func pausedInstance(reason string) *unstructured.Unstructured {
	vmi := objectWithStatus("VirtualMachineInstance", "", "Running")
	_ = unstructured.SetNestedSlice(vmi.Object, []any{
		map[string]any{"type": "Ready", "status": "False"},
		map[string]any{"type": "Paused", "status": "True", "reason": reason},
	}, "status", "conditions")
	return vmi
}

func TestRuntimeStatusTellsAPausedVMFromARunningOne(t *testing.T) {
	dv := objectWithStatus("DataVolume", "", "Succeeded")
	cases := []struct {
		name, printable string
		vmi             *unstructured.Unstructured
		want            string
	}{
		{"paused by KubeVirt on a disk error", "Paused", pausedInstance("PausedIOError"), "Paused"},
		{"paused by someone", "Paused", pausedInstance("PausedByUser"), "Paused"},
		{"running", "Running", objectWithStatus("VirtualMachineInstance", "", "Running"), "Running"},
		// KubeVirt puts Stopping before Paused (pkg/virt-controller/watch/vm/vm.go setPrintableStatus): a paused VM
		// that is asked to stop waits out its grace period, and the screen offers a force stop meanwhile.
		{"paused and stopping", "Stopping", pausedInstance("PausedIOError"), "Stopping"},
		{"stopping", "Stopping", objectWithStatus("VirtualMachineInstance", "", "Running"), "Stopping"},
	}
	for _, c := range cases {
		if got := runtimeStatus(objectWithStatus("VirtualMachine", c.printable, ""), c.vmi, dv); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRuntimeDetailSaysWhyAVMIsPaused(t *testing.T) {
	dv := objectWithStatus("DataVolume", "", "Succeeded")
	cases := []struct {
		reason, want string
	}{
		{"PausedIOError", "IOError"},
		{"PausedByUser", "User"},
		{"PausedByMigrationMonitor", "Other"},
		{"", "Other"},
	}
	for _, c := range cases {
		detail := runtimeDetail(testVirtualMachine(), objectWithStatus("VirtualMachine", "Paused", ""), pausedInstance(c.reason), dv, nil, nil, nil)
		if detail.RuntimeStatus != "Paused" || detail.PauseReason != c.want {
			t.Errorf("%q: got %s/%q, want Paused/%q", c.reason, detail.RuntimeStatus, detail.PauseReason, c.want)
		}
		if detail.ConsoleAvailable {
			t.Errorf("%q: a paused VM's console is offered", c.reason)
		}
	}
	stopping := runtimeDetail(testVirtualMachine(), objectWithStatus("VirtualMachine", "Stopping", ""), pausedInstance("PausedByUser"), dv, nil, nil, nil)
	if !stopping.ConsoleAvailable || stopping.PauseReason != "" {
		t.Errorf("a stopping VM: console %t, pause reason %q; its guest still runs", stopping.ConsoleAvailable, stopping.PauseReason)
	}
	// Stopped before it booted: KubeVirt refuses the console of an instance that is not running.
	unbooted := runtimeDetail(testVirtualMachine(), objectWithStatus("VirtualMachine", "Stopping", ""), objectWithStatus("VirtualMachineInstance", "", "Scheduling"), dv, nil, nil, nil)
	if unbooted.RuntimeStatus != "Stopping" || unbooted.ConsoleAvailable {
		t.Errorf("a VM stopped before it booted: %s, console %t; want Stopping and no console", unbooted.RuntimeStatus, unbooted.ConsoleAvailable)
	}
	running := runtimeDetail(testVirtualMachine(), objectWithStatus("VirtualMachine", "Running", ""), objectWithStatus("VirtualMachineInstance", "", "Running"), dv, nil, nil, nil)
	if running.PauseReason != "" {
		t.Errorf("a running VM has pause reason %q", running.PauseReason)
	}
}
