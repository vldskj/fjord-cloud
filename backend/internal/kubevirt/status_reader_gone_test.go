package kubevirt

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A deleted VM is gone once neither the VirtualMachine nor its instance is left; its disks may still be going.
func TestVirtualMachineGoneWaitsForTheVMAndItsInstance(t *testing.T) {
	object := func(kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kubevirt.io/v1", "kind": kind, "metadata": map[string]any{"name": "platform-web", "namespace": "fjord-vms"},
		}}
	}
	vm := domain.VirtualMachine{ID: "platform-web"}
	for _, c := range []struct {
		name    string
		objects []runtime.Object
		gone    bool
	}{
		{"both", []runtime.Object{object("VirtualMachine"), object("VirtualMachineInstance")}, false},
		{"instance left", []runtime.Object{object("VirtualMachineInstance")}, false},
		{"vm left", []runtime.Object{object("VirtualMachine")}, false},
		{"none", nil, true},
	} {
		reader := &StatusReader{namespace: "fjord-vms", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), c.objects...)}
		gone, err := reader.VirtualMachineGone(context.Background(), vm)
		if err != nil || gone != c.gone {
			t.Errorf("%s: gone %v, %v; want %v", c.name, gone, err, c.gone)
		}
	}
}
