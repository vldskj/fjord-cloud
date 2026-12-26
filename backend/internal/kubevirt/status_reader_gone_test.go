package kubevirt

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		reader := leftReader(c.objects)
		left, err := reader.VirtualMachineLeft(context.Background(), vm)
		gone := len(left) == 0
		if err != nil || gone != c.gone {
			t.Errorf("%s: gone %v, %v; want %v", c.name, gone, err, c.gone)
		}
	}
}

// A deleted VM's disks count against its project until they are gone, so the VM is not gone before them: every root
// disk it has had, and its CD-ROMs, as DataVolumes or claims.
func TestVirtualMachineGoneWaitsForItsDisks(t *testing.T) {
	disk := func(kind, name string) *unstructured.Unstructured {
		apiVersion := "v1"
		if kind == "DataVolume" {
			apiVersion = "cdi.kubevirt.io/v1beta1"
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		}}
	}
	vm := domain.VirtualMachine{ID: "platform-web", RootDiskGeneration: 1, RevertDisk: 2, InstallISOAttached: true}
	for _, c := range []struct {
		name    string
		objects []runtime.Object
		gone    bool
	}{
		{"root disk claim", []runtime.Object{disk("PersistentVolumeClaim", "platform-web-rootdisk")}, false},
		{"root disk data volume", []runtime.Object{disk("DataVolume", "platform-web-rootdisk-r1")}, false},
		{"a reverted disk", []runtime.Object{disk("PersistentVolumeClaim", "platform-web-rootdisk-r2")}, false},
		{"cd-rom", []runtime.Object{disk("PersistentVolumeClaim", CDROMName("platform-web", 0))}, false},
		{"another vm's disk", []runtime.Object{disk("PersistentVolumeClaim", "platform-web2-rootdisk")}, true},
		{"none", nil, true},
	} {
		reader := leftReader(c.objects)
		left, err := reader.VirtualMachineLeft(context.Background(), vm)
		gone := len(left) == 0
		if err != nil || gone != c.gone {
			t.Errorf("%s: gone %v, %v; want %v", c.name, gone, err, c.gone)
		}
	}
}

// leftReader reads a cluster holding objects, as VirtualMachineLeft lists it.
func leftReader(objects []runtime.Object) *StatusReader {
	return &StatusReader{namespace: "fjord-vms", client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}:         "VirtualMachineList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
		{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}:             "PersistentVolumeClaimList",
	}, objects...)}
}
