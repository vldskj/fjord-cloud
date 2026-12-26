package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Deleting a volume or VM leaves the disks the database does not know, as after a restored backup: one may be what a
// VM still uses. They are named in the log for a person to look at; nothing else of a like name is.
func TestDisksTheDatabaseDoesNotKnowAreOnlyNamed(t *testing.T) {
	v := domain.Volume{ID: "platform-data", ProjectID: "platform", DiskGeneration: 1}
	fjord := func(more map[string]any) map[string]any {
		labels := map[string]any{"app.kubernetes.io/name": "fjord"}
		for k, val := range more {
			labels[k] = val
		}
		return labels
	}
	mine := fjord(map[string]any{"fjord-cloud.io/volume": volumeHash(v.ID)})
	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", RootDiskGeneration: 1, RevertDisk: 2}
	applier := &recordingApplier{existing: []map[string]any{
		clusterDisk("DataVolume", "platform-data-volume", mine, nil),
		clusterDisk("DataVolume", "platform-data-volume-r4", mine, nil),
		// CDI sets managed-by on the claims it makes.
		clusterDisk("PersistentVolumeClaim", "platform-data-volume-r4", fjord(map[string]any{"fjord-cloud.io/volume": volumeHash(v.ID), "app.kubernetes.io/managed-by": "cdi-controller"}), nil),
		clusterDisk("DataVolume", "platform-data-volume-r07", mine, nil),
		clusterDisk("DataVolume", "platform-data2-volume-r4", mine, nil),
		clusterDisk("DataVolume", "platform-data-volume-r5", fjord(map[string]any{"fjord-cloud.io/volume": volumeHash("platform-other")}), nil),
		clusterDisk("DataVolume", "platform-web-rootdisk-r1", fjord(map[string]any{"fjord-cloud.io/vm-id": vm.ID}), nil),
		clusterDisk("DataVolume", "platform-web-rootdisk-r3", fjord(nil), map[string]any{"fjord-cloud.io/vm-id": vm.ID}),
		clusterDisk("DataVolume", "platform-web-rootdisk-r6", fjord(map[string]any{"fjord-cloud.io/vm-id": "platform-other"}), nil),
	}}
	p := NewProvisioner("fjord-vms", "", applier)
	if got, want := p.VolumeDisksUnknown(context.Background(), v), []string{"DataVolume platform-data-volume-r4", "PersistentVolumeClaim platform-data-volume-r4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("volume: %v, want %v", got, want)
	}
	if got, want := p.RootDisksUnknown(context.Background(), vm), []string{"DataVolume platform-web-rootdisk-r3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("vm: %v, want %v", got, want)
	}
	if err := p.DeleteVolume(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	if got := deletedNames(applier); !reflect.DeepEqual(got, []string{"DataVolume/platform-data-volume", "PersistentVolumeClaim/platform-data-volume",
		"DataVolume/platform-data-volume-r1", "PersistentVolumeClaim/platform-data-volume-r1"}) {
		t.Errorf("deleted %v", got)
	}
	// A listing that fails names nothing and stops nothing.
	applier.listErr = errors.New("cluster down")
	if got := p.VolumeDisksUnknown(context.Background(), v); got != nil {
		t.Errorf("listing failed: %v", got)
	}
}
