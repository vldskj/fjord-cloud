package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// keptNames are the objects patched to be kept, as "kind name".
func keptNames(a *recordingApplier) []string {
	var out []string
	for _, r := range a.patchedResources {
		if metadataOf(r, "annotations")[keptAnnotation] != nil {
			out = append(out, r["kind"].(string)+" "+nameOf(r))
		}
	}
	return out
}

// A revert's new disk that is in the cluster already was made by something else, as with a database restored
// from a backup older than the disk: taking it over would move the volume onto what was written there, not onto
// the snapshot. Making it fails, and the disk in the way is marked to be kept. Making it again within one attempt
// is not stopped.
func TestARevertDiskInTheWayIsNotTakenOver(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", DiskGeneration: 2, RevertDisk: 3, RevertingTo: "s1"}
	mine := map[string]any{"fjord-cloud.io/volume": volumeHash(v.ID)}
	for _, c := range []struct {
		name string
		in   map[string]any
		kept []string
	}{
		{"data volume", clusterDisk("DataVolume", "platform-data-volume-r3", mine, nil),
			[]string{"DataVolume platform-data-volume-r3", "PersistentVolumeClaim platform-data-volume-r3"}},
		{"claim", clusterDisk("PersistentVolumeClaim", "platform-data-volume-r3", mine, nil),
			[]string{"DataVolume platform-data-volume-r3", "PersistentVolumeClaim platform-data-volume-r3"}},
	} {
		applier := &recordingApplier{existing: []map[string]any{c.in}}
		p := NewProvisioner("fjord-vms", "", applier)
		if err := p.CreateRevertDisk(context.Background(), v); !errors.Is(err, ErrMadeElsewhere) {
			t.Errorf("%s: %v", c.name, err)
		}
		if len(applier.resources) != 0 || !reflect.DeepEqual(keptNames(applier), c.kept) {
			t.Errorf("%s: made %d, kept %v", c.name, len(applier.resources), keptNames(applier))
		}
	}

	applier := &recordingApplier{}
	p := NewProvisioner("fjord-vms", "", applier)
	if err := p.CreateRevertDisk(context.Background(), v); err != nil || len(applier.resources) != 1 {
		t.Fatalf("made %d: %v", len(applier.resources), err)
	}
	if err := applier.Create(context.Background(), applier.resources[0]); err != nil {
		t.Errorf("made again in the same attempt: %v", err)
	}
	if err := p.CreateRevertDisk(context.Background(), v); !errors.Is(err, ErrMadeElsewhere) {
		t.Errorf("made again in another attempt: %v", err)
	}

	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", RootDiskGeneration: 1, RevertDisk: 2, RevertingTo: "s1", RootDiskBytes: 1 << 30}
	applier = &recordingApplier{existing: []map[string]any{clusterDisk("DataVolume", "platform-web-rootdisk-r2", nil, nil)}}
	p = NewProvisioner("fjord-vms", "", applier)
	if err := p.CreateRootRevertDisk(context.Background(), vm); !errors.Is(err, ErrMadeElsewhere) || len(applier.resources) != 0 {
		t.Errorf("root disk in the way: made %d, %v", len(applier.resources), err)
	}
}

// A disk marked to be kept is never taken for stale.
func TestKeptDisksAreNotStale(t *testing.T) {
	dv := func(name string, labels map[string]any, kept bool) runtime.Object {
		obj := clusterDisk("DataVolume", name, labels, nil)
		if kept {
			obj["metadata"].(map[string]any)["annotations"] = map[string]any{keptAnnotation: "in the way of a new disk"}
		}
		obj["status"] = map[string]any{"phase": "Succeeded"}
		return &unstructured.Unstructured{Object: obj}
	}
	vol := map[string]any{"fjord-cloud.io/volume": volumeHash("platform-data")}
	vmLabels := map[string]any{"fjord-cloud.io/vm-id": "platform-web"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:    "DataVolumeList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}: "VirtualMachineInstanceList",
	},
		dv("platform-data-volume", vol, false), dv("platform-data-volume-r1", vol, false), dv("platform-data-volume-r3", vol, true),
		dv("platform-web-rootdisk", vmLabels, false), dv("platform-web-rootdisk-r1", vmLabels, false), dv("platform-web-rootdisk-r2", vmLabels, true))
	r := NewStatusReader("fjord-vms", "", client)
	states, err := r.VolumeStates(context.Background(), []domain.Volume{{ID: "platform-data", DiskGeneration: 1, RevertDisk: 3}})
	if err != nil || !reflect.DeepEqual(states["platform-data"].StaleDisks, []int{0}) {
		t.Errorf("volume stale disks %v, %v", states["platform-data"].StaleDisks, err)
	}
	roots, err := r.RootDiskStates(context.Background(), []domain.VirtualMachine{{ID: "platform-web", RootDiskGeneration: 1, RevertDisk: 2}})
	if err != nil || !reflect.DeepEqual(roots["platform-web"].StaleDisks, []int{0}) {
		t.Errorf("root stale disks %v, %v", roots["platform-web"].StaleDisks, err)
	}
}

// The cluster's Create lets the same attempt through again and stops any other.
func TestDynamicCreateTellsAttemptsApart(t *testing.T) {
	a := &DynamicApplier{client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	disk := func(attempt string) map[string]any {
		obj := clusterDisk("DataVolume", "platform-data-volume-r3", nil, map[string]any{attemptAnnotation: attempt})
		return obj
	}
	if err := a.Create(context.Background(), disk("a1")); err != nil {
		t.Fatal(err)
	}
	if err := a.Create(context.Background(), disk("a1")); err != nil {
		t.Errorf("same attempt: %v", err)
	}
	if err := a.Create(context.Background(), disk("a2")); !errors.Is(err, ErrMadeElsewhere) {
		t.Errorf("another attempt: %v", err)
	}
	if err := a.Create(context.Background(), disk("")); !errors.Is(err, ErrMadeElsewhere) {
		t.Errorf("no attempt: %v", err)
	}
}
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
