package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// VMDeleteSync finishes the deletion of VMs the cluster was still holding when it was asked for: once a VM and its
// instance are gone, its chosen address goes back to the subnet and its row is deleted. Until then it shows as
// Deleting and counts in its project, and it can be forced off.
type VMDeleteSync struct {
	store       Store
	provisioner Provisioner
	reader      StatusReader
	network     NetworkProvisioner
	vmLocks     *vpcLocks
	failures    failureLog
}

func (s *VMDeleteSync) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *VMDeleteSync) round(ctx context.Context) {
	vms, err := s.store.ListDeletingVirtualMachines(ctx)
	failures := map[string]error{}
	if err != nil {
		failures["list"] = err
	}
	for _, vm := range vms {
		if err := s.finish(ctx, vm); err != nil {
			failures["vm "+vm.ID] = err
		}
	}
	s.failures.log(failures)
}

func (s *VMDeleteSync) finish(ctx context.Context, vm domain.VirtualMachine) error {
	unlock, err := s.vmLocks.lock(ctx, "vm/"+vm.ID)
	if err != nil {
		return err
	}
	defer unlock()
	vm, err = s.store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
	if err != nil || vm.Status != domain.VirtualMachineDeleting {
		return nil // deleted meanwhile
	}
	// Again, for what an earlier attempt left: a disk whose deletion failed, say.
	if err := s.provisioner.DeleteVirtualMachine(ctx, vm); err != nil {
		return err
	}
	_, err = finishVMDelete(ctx, s.store, s.reader, s.network, vm)
	return err
}

// finishVMDelete deletes a VM's row and gives its chosen address back once the cluster has let the VM go, and tells
// whether it had.
func finishVMDelete(ctx context.Context, store Store, reader StatusReader, network NetworkProvisioner, vm domain.VirtualMachine) (bool, error) {
	gone, err := reader.VirtualMachineGone(ctx, vm)
	if err != nil || !gone {
		return false, err
	}
	release := chosenAddressRelease(ctx, store, network, vm)
	if err := store.DeleteVirtualMachine(ctx, vm.ProjectID, vm.ID); err != nil {
		return false, err
	}
	release()
	return true, nil
}

// refuseWhileVMDeleting answers 409 for a change to a VM being deleted, and tells whether it may go on.
func refuseWhileVMDeleting(w http.ResponseWriter, vm domain.VirtualMachine) bool {
	if vm.Status == domain.VirtualMachineDeleting {
		writeError(w, http.StatusConflict, "VM_DELETING", "the virtual machine is being deleted")
		return false
	}
	return true
}
