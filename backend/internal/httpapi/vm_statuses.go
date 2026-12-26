package httpapi

import (
	"context"
	"log"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// showVMStatuses puts on a project's VMs what the cluster says of them. One the cluster cannot tell of in time keeps
// the status it has in the database.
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
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	statuses, err := reader.VirtualMachineStatuses(ctx, projectID, asked)
	if err != nil {
		log.Printf("read VM statuses of %s: %v", projectID, err)
	}
	for i := range vms {
		if status := statuses[vms[i].ID]; status != "" {
			vms[i].Status = status
		}
	}
}
