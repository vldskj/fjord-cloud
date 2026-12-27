package kubevirt

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestPreflightTellsOfBackups(t *testing.T) {
	job := func(status map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "CronJob",
			"metadata": map[string]any{"name": "backup", "namespace": "sys"}, "status": status}}
	}
	for name, c := range map[string]struct {
		object *unstructured.Unstructured
		status string
	}{
		"recent":  {job(map[string]any{"lastSuccessfulTime": time.Now().Add(-6 * time.Hour).UTC().Format(time.RFC3339)}), "OK"},
		"old":     {job(map[string]any{"lastSuccessfulTime": time.Now().Add(-14 * time.Hour).UTC().Format(time.RFC3339)}), "Warning"},
		"never":   {job(map[string]any{}), "Warning"},
		"missing": {job(nil), "Warning"},
	} {
		r := NewStatusReader("fjord-vms", "kv", dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), c.object))
		r.UseBackups("sys/backup")
		if name == "missing" {
			r.UseBackups("sys/another")
		}
		if got := r.backupCheck(context.Background()); got.Status != c.status || got.Message == "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
