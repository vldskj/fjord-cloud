package httpapi

import (
	"context"
	"log"
	"net/http"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

type vmVolumeLister interface {
	ListVolumesOfVM(ctx context.Context, projectID, vmID string) ([]domain.Volume, error)
}

// nameFailedDisk gives a disk the name that the user knows it by.
func nameFailedDisk(ctx context.Context, store vmVolumeLister, vm domain.VirtualMachine, disk *domain.FailedDisk) {
	if disk == nil || disk.Kind != domain.DiskVolume {
		return
	}
	disk.Name = disk.Disk
	attached, err := store.ListVolumesOfVM(ctx, vm.ProjectID, vm.ID)
	if err != nil {
		log.Printf("vm %s: read its volumes: %v", vm.ID, err)
	}
	for _, v := range attached {
		if kubevirt.IsDiskOf(disk.Disk, v.ID) {
			disk.Name = v.Name
		}
	}
}

// refuseStart answers the request and returns false when a disk that could not be made keeps the VM from starting. When
// that cannot be told the VM may start: it is off already.
func refuseStart(ctx context.Context, w http.ResponseWriter, store vmVolumeLister, reader StatusReader, vm domain.VirtualMachine) bool {
	disk, err := reader.FailedDisk(ctx, vm.ID)
	if err != nil {
		log.Printf("start %s: read its disks: %v", vm.ID, err)
	}
	if disk == nil {
		return true
	}
	nameFailedDisk(ctx, store, vm, disk)
	writeFailedDisk(w, disk, "", "keeps the virtual machine from starting")
	return false
}

// refuseTurningOff answers the request and returns false when a running VM would not start again because of a disk that could
// not be made, or when that cannot be told.
func refuseTurningOff(ctx context.Context, w http.ResponseWriter, store vmVolumeLister, reader StatusReader, vm domain.VirtualMachine) bool {
	disk, err := reader.FailedDisk(ctx, vm.ID)
	if err != nil {
		log.Printf("vm %s: read its disks: %v", vm.ID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not read the virtual machine's disks; try again")
		return false
	}
	if disk == nil {
		return true
	}
	nameFailedDisk(ctx, store, vm, disk)
	writeFailedDisk(w, disk, "_RUNNING", "would keep the virtual machine from starting again")
	return false
}

func writeFailedDisk(w http.ResponseWriter, disk *domain.FailedDisk, when, what string) {
	refusal := map[string]string{"code": "VM_CDROM_FAILED" + when, "message": "a CD-ROM that could not be made " + what}
	switch disk.Kind {
	case domain.DiskRoot:
		refusal = map[string]string{"code": "VM_ROOT_DISK_FAILED" + when, "message": "the root disk could not be made, which " + what}
	case domain.DiskInstallISO, domain.DiskDriverISO:
		if when != "" { // these are only taken out of a VM that is off
			refusal["code"] = "VM_INSTALL_CDROM_FAILED" + when
		}
	case domain.DiskVolume:
		refusal = map[string]string{"code": "VM_DISK_FAILED" + when, "message": "a disk that could not be made " + what, "name": disk.Name}
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": refusal})
}
