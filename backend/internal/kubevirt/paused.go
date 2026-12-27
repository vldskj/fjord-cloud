package kubevirt

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// pauseReason says why a VMI is paused, from the reason of KubeVirt's Paused condition: PausedIOError when the
// domain stopped on a disk error, PausedByUser when someone paused it (kubevirt v1.9.1 pkg/virt-handler/vm.go:1196-1236).
func pauseReason(vmi *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(vmi.Object, "status", "conditions")
	for _, c := range conditions {
		condition, _ := c.(map[string]any)
		if condition["type"] != "Paused" || condition["status"] != "True" {
			continue
		}
		switch condition["reason"] {
		case "PausedIOError":
			return "IOError"
		case "PausedByUser":
			return "User"
		}
	}
	return "Other"
}

// consoleOpen says whether a VM in this runtime status, with its instance in vmiPhase, has a console: its guest runs.
// A stopping guest still does, and one that does not shut down is watched from there, once its instance runs: KubeVirt
// refuses the console of one that is not running yet. A paused guest does not run.
func consoleOpen(runtime, vmiPhase string) bool {
	return runtime == "Running" || runtime == "Stopping" && vmiPhase == "Running"
}

// ConsoleOpen is consoleOpen for the API.
func ConsoleOpen(runtime, vmiPhase string) bool { return consoleOpen(runtime, vmiPhase) }
