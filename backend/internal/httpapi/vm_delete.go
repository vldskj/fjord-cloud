package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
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
	locks       *vpcLocks // of VPCs
	failures    failureLog
	leftovers   leftoverLog
}

func (s *VMDeleteSync) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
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
	deleting := map[string]bool{}
	for _, vm := range vms {
		deleting[vm.ID] = true
		if err := s.finish(ctx, vm); err != nil {
			failures["vm "+vm.ID] = err
		}
	}
	s.failures.log(failures)
	if err == nil {
		s.leftovers.keepOnly(deleting)
	}
}

// leftoverLog tells, for a VM the cluster holds on to, what of it is left: once it has been left for leftoverAfter,
// and again every leftoverAfter while it is. A disk that does not go keeps its VM Deleting with nothing else to say so.
type leftoverLog struct {
	now    func() time.Time
	printf func(format string, args ...any)
	// since is when each VM was first seen left, by this API; told is when that was last logged.
	since, told map[string]time.Time
}

const leftoverAfter = 10 * time.Minute

// note takes what is left of a VM; nothing means it is gone.
func (l *leftoverLog) note(vmID string, left []string) {
	if len(left) == 0 {
		delete(l.since, vmID)
		delete(l.told, vmID)
		return
	}
	if l.since == nil {
		l.since, l.told = map[string]time.Time{}, map[string]time.Time{}
	}
	now := l.now()
	since, ok := l.since[vmID]
	if !ok {
		l.since[vmID] = now
		return
	}
	if now.Sub(since) < leftoverAfter || now.Sub(l.told[vmID]) < leftoverAfter {
		return
	}
	l.told[vmID] = now
	l.printf("vm delete: %s is still held after %s: %s", vmID, now.Sub(since).Round(time.Minute), strings.Join(left, ", "))
}

// keepOnly forgets the VMs no longer being deleted.
func (l *leftoverLog) keepOnly(deleting map[string]bool) {
	for id := range l.since {
		if !deleting[id] {
			delete(l.since, id)
			delete(l.told, id)
		}
	}
}

func (s *VMDeleteSync) finish(ctx context.Context, vm domain.VirtualMachine) (err error) {
	defer crash.Into(&err, "vm delete "+vm.ID)
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	unlock, err := s.vmLocks.lock(ctx, "vm/"+vm.ID)
	if err != nil {
		return err
	}
	defer unlock()
	vm, err = s.store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && vm.Status != domain.VirtualMachineDeleting {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	// The VPC's lock after the VM's, as the delete takes them: a VM made meanwhile may ask for the address given back.
	if vm.SubnetID != "" {
		subnet, err := s.store.GetSubnet(ctx, vm.ProjectID, vm.SubnetID)
		if err != nil {
			return err
		}
		unlockVPC, err := s.locks.lock(ctx, subnet.NetworkID)
		if err != nil {
			return err
		}
		defer unlockVPC()
	}
	// Again, for what an earlier attempt left: a disk whose deletion failed, say.
	if err := s.provisioner.DeleteVirtualMachine(ctx, vm); err != nil {
		return err
	}
	left, err := finishVMDelete(ctx, s.store, s.reader, s.network, vm)
	if err == nil {
		s.leftovers.note(vm.ID, left)
	}
	return err
}

// finishVMDelete deletes a VM's row and gives its chosen address back once the cluster has let the VM go, and tells
// what of it the cluster still holds: nothing once it has gone.
func finishVMDelete(ctx context.Context, store Store, reader StatusReader, network NetworkProvisioner, vm domain.VirtualMachine) ([]string, error) {
	left, err := reader.VirtualMachineLeft(ctx, vm)
	if err != nil || len(left) > 0 {
		return left, err
	}
	release := chosenAddressRelease(ctx, store, network, vm)
	if err := store.DeleteVirtualMachine(ctx, vm.ProjectID, vm.ID); err != nil {
		return nil, err
	}
	release()
	return nil, nil
}

// refuseWhileVMDeleting answers 409 for a change to a VM being deleted, and tells whether it may go on.
func refuseWhileVMDeleting(w http.ResponseWriter, vm domain.VirtualMachine) bool {
	if vm.Status == domain.VirtualMachineDeleting {
		writeError(w, http.StatusConflict, "VM_DELETING", "the virtual machine is being deleted")
		return false
	}
	return true
}
