package kubevirt

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func cdiConfig(overheads map[string]any) map[string]any {
	return map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "CDIConfig", "metadata": map[string]any{"name": "config"},
		"status": map[string]any{"filesystemOverhead": overheads}}
}

func claim(name string, request, capacity string) map[string]any {
	c := map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": name, "namespace": "fjord-vms"},
		"spec": map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": request}}}}
	if capacity != "" {
		c["status"] = map[string]any{"capacity": map[string]any{"storage": capacity}}
	}
	return c
}

// A volume's current disk is asked for the size the database gives it, with the room CDI leaves for the file system
// of its storage class, as CDI asked for it when it made the disk; the patch carries that size and nothing else.
func TestGrowVolumeDisksAsksForTheSizeLikeCDI(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.1", "storageClass": map[string]any{"fjord-sc": "0.06"}}),
		claim("platform-data-volume", "21474836480", "21474836480"),    // the old disk, 20 GiB: not this volume's any more
		claim("platform-data-volume-r1", "22763326669", "22763326669"), // 20 GiB with CDI's room
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	v := domain.Volume{ID: "platform-data", SizeBytes: 40 << 30, DiskGeneration: 1}
	if err := p.GrowVolumeDisks(context.Background(), []domain.Volume{v}); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": "platform-data-volume-r1", "namespace": "fjord-vms"},
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "45526653338"}}}}}
	if !reflect.DeepEqual(applier.patchedResources, want) {
		t.Fatalf("patched %v, want %v", applier.patchedResources, want)
	}
}

// A disk that asks for as much already, or more, is left as it is: a disk is never asked for less.
func TestGrowVolumeDisksNeverAsksForLess(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06"}),
		claim("platform-a-volume", "22763326669", ""),
		claim("platform-b-volume", "100Gi", ""),
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	volumes := []domain.Volume{{ID: "platform-a", SizeBytes: 20 << 30}, {ID: "platform-b", SizeBytes: 40 << 30}, {ID: "platform-gone", SizeBytes: 40 << 30}}
	if err := p.GrowVolumeDisks(context.Background(), volumes); err != nil {
		t.Fatal(err)
	}
	if len(applier.patchedResources) != 0 {
		t.Fatalf("patched %v", applier.patchedResources)
	}
}

// Without CDI's room for the file system the size is not guessed: nothing is asked for.
func TestGrowVolumeDisksWithoutCDIConfigAsksForNothing(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{claim("platform-a-volume", "1Gi", "")}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	err := p.GrowVolumeDisks(context.Background(), []domain.Volume{{ID: "platform-a", SizeBytes: 40 << 30}})
	if err == nil || !strings.Contains(err.Error(), "CDIConfig") || len(applier.patchedResources) != 0 {
		t.Fatalf("err %v, patched %v", err, applier.patchedResources)
	}
}

// A grown volume reverted to a snapshot taken before it grew gets a disk of its size now: the snapshot's data on a
// larger disk, as a volume made from that snapshot at that size would have.
func TestARevertOfAGrownVolumeKeepsItsSize(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", SizeBytes: 40 << 30, RevertDisk: 2, RevertingTo: "old"}
	dv := BuildRevertDataVolume("fjord-vms", "fjord-sc", "", v)
	storage := dv["spec"].(map[string]any)["storage"].(map[string]any)
	if got := storage["resources"].(map[string]any)["requests"].(map[string]any)["storage"]; got != "40Gi" {
		t.Fatalf("asks for %v", got)
	}
}

// A VM's current root disk is asked for the VM's root disk size as it was made: exactly, rounded up to a MiB, since
// root disks are made with the pvc API, which CDI does not add to, whatever overhead CDIConfig has (140.99: a 2Gi
// root DataVolume has a 2Gi claim). Nothing else of the claim is patched.
func TestGrowRootDisksAsksForTheirSize(t *testing.T) {
	applier := &recordingApplier{existing: []map[string]any{
		cdiConfig(map[string]any{"global": "0.06", "storageClass": map[string]any{"fjord-sc": "0.06"}}), // not for root disks
		claim("platform-web-rootdisk", "20Gi", "20Gi"),
		claim("platform-web-rootdisk-r2", "20Gi", "20Gi"),
		claim("platform-db-rootdisk", "40Gi", "40Gi"),
	}}
	p := NewProvisioner("fjord-vms", "fjord-sc", applier)
	vms := []domain.VirtualMachine{
		{ID: "platform-web", RootDiskBytes: 30 << 30, RootDiskGeneration: 2},
		{ID: "platform-db", RootDiskBytes: 30 << 30}, // asks for more already
		{ID: "platform-new", RootDiskBytes: 30 << 30},
	}
	if err := p.GrowRootDisks(context.Background(), vms); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": "platform-web-rootdisk-r2", "namespace": "fjord-vms"},
		"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "32212254720"}}}}}
	if !reflect.DeepEqual(applier.patchedResources, want) {
		t.Fatalf("patched %v, want %v", applier.patchedResources, want)
	}
}

// A VM's detail says when its root disk is growing, and what the cluster says against it.
func TestTheDetailSaysWhenTheRootDiskIsGrowing(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-web", RootDiskBytes: 30 << 30}
	for _, c := range []struct {
		pvc     map[string]any
		growing bool
	}{
		{claim("platform-web-rootdisk", "20Gi", "20Gi"), true},
		{claim("platform-web-rootdisk", "30Gi", "20Gi"), true},
		{claim("platform-web-rootdisk", "30Gi", "30Gi"), false},
	} {
		detail := runtimeDetail(vm, nil, nil, nil, &unstructured.Unstructured{Object: c.pvc}, nil, nil)
		if detail.RootDiskGrowing != c.growing {
			t.Errorf("%v: growing %v", c.pvc["spec"], detail.RootDiskGrowing)
		}
	}
	refused := claim("platform-web-rootdisk", "30Gi", "20Gi")
	refused["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "ControllerResizeError", "status": "True", "message": "no room"}}
	if detail := runtimeDetail(vm, nil, nil, nil, &unstructured.Unstructured{Object: refused}, nil, nil); detail.RootDiskGrowMessage != "no room" {
		t.Fatalf("message %q", detail.RootDiskGrowMessage)
	}
}

// Where disks cannot grow, a VM's root disk is not growing either.
func TestARootDiskGrowsOnlyWhereDisksCan(t *testing.T) {
	growing := domain.VirtualMachineDetail{RootDiskGrowing: true, RootDiskGrowMessage: "no room"}
	for allow, want := range map[bool]bool{true: true, false: false} {
		class := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
			"metadata": map[string]any{"name": "kvirt"}, "allowVolumeExpansion": allow}}
		r := NewStatusReader("fjord-vms", "kvirt", dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), class))
		detail := growing
		r.rootDiskGrowthWhereDisksGrow(context.Background(), &detail)
		if detail.RootDiskGrowing != want || (detail.RootDiskGrowMessage != "") != want {
			t.Errorf("allowed %v: %+v", allow, detail)
		}
	}
}
