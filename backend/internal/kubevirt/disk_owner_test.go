package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// clusterDisk is a DataVolume (or claim, for kind PersistentVolumeClaim) as the cluster lists it.
func clusterDisk(kind, name string, labels, annotations map[string]any) map[string]any {
	apiVersion := "cdi.kubevirt.io/v1beta1"
	if kind == "PersistentVolumeClaim" {
		apiVersion = "v1"
	}
	meta := map[string]any{"name": name, "namespace": "fjord-vms"}
	if labels != nil {
		meta["labels"] = labels
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
}

// deletedNames are the names of the objects of kind deleted, sorted.
func deletedOfKind(a *recordingApplier, kind string) []string {
	var out []string
	for _, r := range a.deletedResources {
		if r["kind"] == kind {
			out = append(out, r["metadata"].(map[string]any)["name"].(string))
		}
	}
	slices.Sort(out)
	return out
}

// A volume's disks numbered past what the database knows, as after a restored backup, go with the volume. Only
// disks labelled with the volume and named as one of its disks: not another volume's, nor anything else of a
// like name.
func TestDeletingAVolumeTakesEveryDiskOfIt(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", DiskGeneration: 1}
	mine := map[string]any{"fjord-cloud.io/volume": volumeHash(v.ID)}
	id := map[string]any{"fjord-cloud.io/volume-id": v.ID}
	applier := &recordingApplier{existing: []map[string]any{
		clusterDisk("DataVolume", "platform-data-volume-r4", mine, id),
		clusterDisk("PersistentVolumeClaim", "platform-data-volume-r4", mine, id),
		// A claim CDI made without the annotation.
		clusterDisk("PersistentVolumeClaim", "platform-data-volume-r6", mine, nil),
		// Labelled alike but named otherwise, or recorded as another volume's.
		clusterDisk("DataVolume", "platform-data-volume-rx", mine, id),
		clusterDisk("DataVolume", "platform-data-volume-r07", mine, id),
		clusterDisk("DataVolume", "platform-data2-volume-r4", mine, id),
		clusterDisk("DataVolume", "platform-data-volume-r9", mine, map[string]any{"fjord-cloud.io/volume-id": "platform-other"}),
		// Named alike but another volume's label.
		clusterDisk("DataVolume", "platform-data-volume-r5", map[string]any{"fjord-cloud.io/volume": volumeHash("platform-other")}, id),
	}}
	p := NewProvisioner("fjord-vms", "", applier)
	if err := p.DeleteVolume(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	want := []string{"platform-data-volume", "platform-data-volume-r1", "platform-data-volume-r4", "platform-data-volume-r6"}
	if got := deletedOfKind(applier, "PersistentVolumeClaim"); !reflect.DeepEqual(got, want) {
		t.Errorf("claims deleted %v, want %v", got, want)
	}
	if got := deletedOfKind(applier, "DataVolume"); !reflect.DeepEqual(got, want) {
		t.Errorf("data volumes deleted %v, want %v", got, want)
	}
}

// When the cluster cannot list the disks, the ones the database knows still go, and the delete fails to be
// tried again.
func TestDeletingAVolumeFailsWhenItsDisksCannotBeListed(t *testing.T) {
	applier := &recordingApplier{listErr: errors.New("cluster down")}
	p := NewProvisioner("fjord-vms", "", applier)
	if err := p.DeleteVolume(context.Background(), domain.Volume{ID: "platform-data"}); err == nil {
		t.Fatal("the delete succeeded")
	}
	if got := deletedOfKind(applier, "PersistentVolumeClaim"); !reflect.DeepEqual(got, []string{"platform-data-volume"}) {
		t.Errorf("claims deleted %v", got)
	}
}

// A VM's root disks numbered past what the database knows go with the VM, and its delete waits for them.
func TestDeletingAVMTakesEveryRootDiskOfIt(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform"}
	fjord := map[string]any{"app.kubernetes.io/managed-by": "fjord"}
	withVM := func(id string) map[string]any {
		return map[string]any{"app.kubernetes.io/managed-by": "fjord", "fjord-cloud.io/vm-id": id}
	}
	applier := &recordingApplier{existing: []map[string]any{
		clusterDisk("DataVolume", "platform-web-rootdisk-r3", fjord, map[string]any{"fjord-cloud.io/vm-id": vm.ID}),
		clusterDisk("PersistentVolumeClaim", "platform-web-rootdisk-r3", fjord, map[string]any{"fjord-cloud.io/vm-id": vm.ID}),
		clusterDisk("PersistentVolumeClaim", "platform-web-rootdisk-r5", withVM(vm.ID), nil),
		// Named alike but another VM's, recorded nowhere, or not named as a root disk.
		clusterDisk("DataVolume", "platform-web-rootdisk-r7", withVM("platform-other"), nil),
		clusterDisk("DataVolume", "platform-web-rootdisk-r8", fjord, nil),
		clusterDisk("DataVolume", "platform-web-rootdisk-r", withVM(vm.ID), nil),
		clusterDisk("DataVolume", "platform-web2-rootdisk-r2", withVM(vm.ID), nil),
	}}
	p := NewProvisioner("fjord-vms", "", applier)
	if err := p.DeleteVirtualMachine(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	want := []string{"platform-web-rootdisk", "platform-web-rootdisk-r3", "platform-web-rootdisk-r5"}
	if got := deletedOfKind(applier, "PersistentVolumeClaim"); !reflect.DeepEqual(got, want) {
		t.Errorf("claims deleted %v, want %v", got, want)
	}

	// The VM is not gone while one of them is left.
	var objects []runtime.Object
	for _, obj := range applier.existing {
		objects = append(objects, &unstructured.Unstructured{Object: obj})
	}
	reader := leftReader(objects)
	left, err := reader.VirtualMachineLeft(context.Background(), vm)
	slices.Sort(left)
	wantLeft := []string{"DataVolume platform-web-rootdisk-r3", "PersistentVolumeClaim platform-web-rootdisk-r3", "PersistentVolumeClaim platform-web-rootdisk-r5"}
	if err != nil || !reflect.DeepEqual(left, wantLeft) {
		t.Errorf("left %v, %v; want %v", left, err, wantLeft)
	}
}
