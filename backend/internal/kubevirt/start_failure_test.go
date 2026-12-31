package kubevirt

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A VM that does not come up is told as failed, with why, for as long as KubeVirt tries it again: also during a try.
func TestAVMThatKeepsFailingToStart(t *testing.T) {
	disk := objectWithStatus("DataVolume", "", "Succeeded")
	for _, c := range []struct {
		printable, phase string
		failures         int64
		want, reason     string
	}{
		{"CrashLoopBackOff", "", 1, "Failed", "CrashLoopBackOff"},
		{"CrashLoopBackOff", "Failed", 3, "Failed", "CrashLoopBackOff"},
		{"Starting", "Scheduling", 3, "Failed", "CrashLoopBackOff"},
		{"ErrImagePull", "Scheduling", 0, "Failed", "ImagePullBackOff"},
		{"ImagePullBackOff", "Scheduling", 0, "Failed", "ImagePullBackOff"},
		{"Starting", "Scheduling", 0, "Provisioning", ""},
		{"Starting", "", 0, "Provisioning", ""},
		{"Running", "Running", 3, "Running", ""}, // KubeVirt takes the count away a moment after
		{"Stopping", "Scheduling", 3, "Stopping", ""},
		{"Stopped", "", 3, "Stopped", ""},
		// KubeVirt says this when it cannot tell, as when the host does not answer.
		{"Unknown", "Unknown", 0, "Unknown", ""},
		{"Unknown", "", 3, "Unknown", ""},
	} {
		vm := objectWithStatus("VirtualMachine", c.printable, "")
		_ = unstructured.SetNestedField(vm.Object, "Always", "spec", "runStrategy")
		if c.failures > 0 {
			_ = unstructured.SetNestedField(vm.Object, c.failures, "status", "startFailure", "consecutiveFailCount")
		}
		var vmi *unstructured.Unstructured
		if c.phase != "" {
			vmi = objectWithStatus("VirtualMachineInstance", "", c.phase)
			// What the registry said names it, which is not for the VM's user.
			_ = unstructured.SetNestedSlice(vmi.Object, []any{map[string]any{"type": "Synchronized", "status": "False",
				"reason": c.printable, "message": "failed to pull registry.internal/launcher"}}, "status", "conditions")
		}
		detail := runtimeDetail(testVirtualMachine(), vm, vmi, disk, nil, nil, nil)
		if detail.RuntimeStatus != c.want {
			t.Errorf("%s, instance %q, %d failures: %s, want %s", c.printable, c.phase, c.failures, detail.RuntimeStatus, c.want)
		}
		if c.reason != "" && (detail.FailureReason != c.reason || detail.FailureMessage != "") {
			t.Errorf("%s, instance %q: reason %q %q, want %q", c.printable, c.phase, detail.FailureReason, detail.FailureMessage, c.reason)
		}
	}
	// What says more than that it does not start is kept.
	vm := objectWithStatus("VirtualMachine", "CrashLoopBackOff", "")
	vmi := objectWithStatus("VirtualMachineInstance", "", "Failed")
	_ = unstructured.SetNestedSlice(vmi.Object, []any{map[string]any{"type": "Synchronized", "status": "False",
		"reason": "FailedBackendStorageCreate", "message": "no default storage class found"}}, "status", "conditions")
	if detail := runtimeDetail(testVirtualMachine(), vm, vmi, disk, nil, nil, nil); detail.RuntimeStatus != "Failed" || detail.FailureReason != "FailedBackendStorageCreate" {
		t.Errorf("%s %q", detail.RuntimeStatus, detail.FailureReason)
	}
}
