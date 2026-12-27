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
