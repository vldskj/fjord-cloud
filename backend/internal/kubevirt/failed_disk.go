package kubevirt

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// FailedDisk is a disk that the VM is to have and that could not be made; nil when there is none. KubeVirt lets a VM run on
// without a disk that was to be attached to it then, but starts none with a failed DataVolume
// (kubevirt v1.9.1 pkg/virt-controller/watch/vmi/lifecycle.go updateStatus).
func (r *StatusReader) FailedDisk(ctx context.Context, vmID string) (*domain.FailedDisk, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}
	vm, err := r.find(ctx, virtualMachines, vmID)
	if err != nil {
		return nil, err
	}
	return r.failedDiskOf(ctx, vm)
}

func (r *StatusReader) failedDiskOf(ctx context.Context, vm *unstructured.Unstructured) (*domain.FailedDisk, error) {
	if vm == nil {
		return nil, nil
	}
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	for _, volume := range volumes {
		volume, _ := volume.(map[string]any)
		name, _, _ := unstructured.NestedString(volume, "dataVolume", "name")
		if name == "" { // a claim has the name of the DataVolume it was made by
			name, _, _ = unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
		}
		if name == "" {
			continue
		}
		dv, err := r.find(ctx, dataVolumes, name)
		if err != nil {
			return nil, err
		}
		if dataVolumeFailed(dv) {
			disk, _ := volume["name"].(string)
			return &domain.FailedDisk{Kind: diskKind(disk), Disk: disk}, nil
		}
	}
	return nil, nil
}

func dataVolumeFailed(dv *unstructured.Unstructured) bool {
	return statusField(dv, "phase") == "Failed"
}

func diskKind(disk string) string {
	switch disk {
	case "rootdisk":
		return domain.DiskRoot
	case mediaDisk:
		return domain.DiskMedia
	case cdromDiskName(0):
		return domain.DiskInstallISO
	case cdromDiskName(1):
		return domain.DiskDriverISO
	}
	return domain.DiskVolume
}

// IsDiskOf says whether a VM's disk of this name is the volume.
func IsDiskOf(disk, volumeID string) bool {
	return disk == volumeDiskName(volumeID)
}
