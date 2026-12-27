package httpapi

import (
	"context"
	"log"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// statusUnknown is the status of what the cluster did not tell of.
const statusUnknown = domain.StatusUnknown

// showVMStatuses puts on a project's VMs what the cluster says of them until ctx ends. One that it does not tell of
// is statusUnknown: the status in the database is only that of when the VM was made.
func showVMStatuses(ctx context.Context, reader StatusReader, projectID string, vms []domain.VirtualMachine) {
	asked := make([]domain.VirtualMachine, 0, len(vms))
	for i := range vms {
		switch {
		case vms[i].Status == domain.VirtualMachineDeleting:
		case vms[i].RevertingTo != "":
			vms[i].Status = vmReverting
		default:
			asked = append(asked, vms[i])
		}
	}
	if len(asked) == 0 {
		return
	}
	statuses, err := reader.VirtualMachineStatuses(ctx, projectID, asked)
	if err != nil {
		log.Printf("read VM statuses of %s: %v", projectID, err)
	}
	for i := range vms {
		if vms[i].Status == domain.VirtualMachineDeleting || vms[i].RevertingTo != "" {
			continue
		}
		vms[i].Status = statuses[vms[i].ID]
		if vms[i].Status == "" {
			vms[i].Status = statusUnknown
		}
	}
}
