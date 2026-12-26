package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A revert's new disk that is in the cluster already was made by something else, as with a database restored
// from a backup older than the disk: taking it over would move the volume onto what was written there, not onto
// the snapshot. Making it fails and leaves the disk as it is.
func TestARevertDiskInTheWayIsNotTakenOver(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", DiskGeneration: 2, RevertDisk: 3, RevertingTo: "s1"}
	mine := map[string]any{"fjord-cloud.io/volume": volumeHash(v.ID)}
	for _, c := range []struct {
		name string
		in   map[string]any
	}{
		{"data volume", clusterDisk("DataVolume", "platform-data-volume-r3", mine, nil)},
		// CDI may have let go of a finished DataVolume and left its claim.
		{"claim", clusterDisk("PersistentVolumeClaim", "platform-data-volume-r3", mine, nil)},
	} {
		applier := &recordingApplier{existing: []map[string]any{c.in}}
		p := NewProvisioner("fjord-vms", "", applier)
		if err := p.CreateRevertDisk(context.Background(), v); !errors.Is(err, domain.ErrDiskInTheWay) {
			t.Errorf("%s: %v", c.name, err)
		}
		if len(applier.resources) != 0 || len(applier.patchedResources) != 0 || len(applier.deletedResources) != 0 {
			t.Errorf("%s: made %d, patched %v, deleted %v", c.name, len(applier.resources), applier.patchedResources, applier.deletedResources)
		}
	}

	applier := &recordingApplier{}
	p := NewProvisioner("fjord-vms", "", applier)
	if err := p.CreateRevertDisk(context.Background(), v); err != nil || len(applier.resources) != 1 {
		t.Fatalf("made %d: %v", len(applier.resources), err)
	}

	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", RootDiskGeneration: 1, RevertDisk: 2, RevertingTo: "s1", RootDiskBytes: 1 << 30}
	applier = &recordingApplier{existing: []map[string]any{clusterDisk("DataVolume", "platform-web-rootdisk-r2", nil, nil)}}
	p = NewProvisioner("fjord-vms", "", applier)
	if err := p.CreateRootRevertDisk(context.Background(), vm); !errors.Is(err, domain.ErrDiskInTheWay) || len(applier.resources) != 0 {
		t.Errorf("root disk in the way: made %d, %v", len(applier.resources), err)
	}
}

// The refusal says, for a person to tell what the disk in the way is, when it was made and from what.
func TestADiskInTheWayIsDescribed(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", DiskGeneration: 2, RevertDisk: 3, RevertingTo: "s1"}
	in := clusterDisk("DataVolume", "platform-data-volume-r3", nil, nil)
	in["metadata"].(map[string]any)["creationTimestamp"] = "2026-12-20T03:04:05Z"
	in["spec"] = map[string]any{"source": map[string]any{"snapshot": map[string]any{"name": SnapshotName("old-snap")}}}
	p := NewProvisioner("fjord-vms", "", &recordingApplier{existing: []map[string]any{in}})
	err := p.CreateRevertDisk(context.Background(), v)
	for _, want := range []string{"DataVolume platform-data-volume-r3", "made 2026-12-20T03:04:05Z", "from snapshot " + SnapshotName("old-snap")} {
		if !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("%v: no %q", err, want)
		}
	}
}

// The cluster's Create makes what is not there and refuses what is.
func TestDynamicCreateRefusesWhatIsThere(t *testing.T) {
	a := &DynamicApplier{client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	disk := func() map[string]any { return clusterDisk("DataVolume", "platform-data-volume-r3", nil, nil) }
	if err := a.Create(context.Background(), disk()); err != nil {
		t.Fatal(err)
	}
	if err := a.Create(context.Background(), disk()); !errors.Is(err, domain.ErrDiskInTheWay) {
		t.Errorf("again: %v", err)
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
