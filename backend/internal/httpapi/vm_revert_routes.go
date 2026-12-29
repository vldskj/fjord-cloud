package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// vmReverting is the status of a VM whose root disk is being reverted to a snapshot.
const vmReverting = "Reverting"

// refuseWhileVMReverting also refuses a VM being deleted.
func refuseWhileVMReverting(w http.ResponseWriter, vm domain.VirtualMachine) bool {
	if !refuseWhileVMDeleting(w, vm) {
		return false
	}
	if vm.RevertingTo != "" {
		writeError(w, http.StatusConflict, "VM_REVERTING", "the virtual machine's root disk is being reverted to a snapshot")
		return false
	}
	return true
}

// refuseWhileRootSnapshotting answers the request and returns false when a snapshot of the VM's root disk is
// still being taken, failed and may still be copying it, or that cannot be known.
func refuseWhileRootSnapshotting(w http.ResponseWriter, r *http.Request, store Store, reader SnapshotStateReader, vm domain.VirtualMachine) bool {
	if reader == nil {
		return true
	}
	pending, err := store.ListUnreadySnapshotsOfVM(r.Context(), vm.ProjectID, vm.ID)
	hold := ""
	if err == nil {
		hold, err = pendingSnapshotHold(r.Context(), store, reader, pending)
	}
	if err != nil {
		log.Printf("check root disk snapshots of %s: %v", vm.ID, err)
		writeError(w, http.StatusServiceUnavailable, "SNAPSHOT_STATE_UNKNOWN", "could not tell whether a snapshot is still being taken; try again")
		return false
	}
	switch hold {
	case kubevirt.SnapshotCreating:
		writeError(w, http.StatusConflict, "SNAPSHOT_IN_PROGRESS", "a snapshot of the virtual machine's root disk is still being taken; try again once it is ready")
		return false
	case kubevirt.SnapshotFailed:
		writeError(w, http.StatusConflict, "SNAPSHOT_FAILED", "a snapshot of the virtual machine's root disk failed and may still be copying it; delete that snapshot first")
		return false
	}
	return true
}

// refuseWhileVMBackedUp answers the request and returns false while a backup of the VM waits or is copied: the VM stays
// as the backup will read it. The caller holds the VM's lock.
func refuseWhileVMBackedUp(w http.ResponseWriter, r *http.Request, store Store, vm domain.VirtualMachine) bool {
	err := store.CheckVMFree(r.Context(), vm.ProjectID, vm.ID)
	if errors.Is(err, storepkg.ErrBackupInProgress) {
		writeError(w, http.StatusConflict, "BACKUP_IN_PROGRESS", err.Error())
		return false
	}
	if errors.Is(err, storepkg.ErrVMRestoring) {
		writeError(w, http.StatusConflict, "VM_RESTORING", err.Error())
		return false
	}
	if err != nil {
		log.Printf("vm %s: look for its backups: %v", vm.ID, err)
		writeError(w, http.StatusInternalServerError, "BACKUP_LOOKUP_FAILED", "could not tell whether a backup of the virtual machine is being made; try again")
		return false
	}
	return true
}

// refuseUnlessHalted answers the request and returns false unless the VM is stopped by its user, so its root
// disk is not being written.
func refuseUnlessHalted(w http.ResponseWriter, r *http.Request, reader SnapshotStateReader, vm domain.VirtualMachine) bool {
	halted, err := reader.VirtualMachineHalted(r.Context(), vm.ID)
	if err != nil {
		log.Printf("read VM %s: %v", vm.ID, err)
		haltedUnknown(w, err)
		return false
	}
	if !halted {
		writeError(w, http.StatusConflict, "VM_RUNNING", "stop the virtual machine first")
		return false
	}
	return true
}

// refuseUnlessRootDiskReady answers the request and returns false unless the VM is in the cluster and its
// root disk is made. A VM gone from the cluster counts as halted, but a revert could never move it onto
// the new disk.
func refuseUnlessRootDiskReady(w http.ResponseWriter, r *http.Request, reader SnapshotStateReader, vm domain.VirtualMachine) bool {
	exists, err := reader.VirtualMachineExists(r.Context(), vm.ID)
	var states map[string]kubevirt.RootDiskState
	if err == nil && exists {
		states, err = reader.RootDiskStates(r.Context(), []domain.VirtualMachine{vm})
	}
	if err != nil {
		log.Printf("read root disk of %s: %v", vm.ID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not read the virtual machine's root disk; try again")
		return false
	}
	if !exists || !states[vm.ID].Ready {
		writeError(w, http.StatusConflict, "VM_DISK_NOT_READY", "the virtual machine is not in the cluster or its root disk is not ready")
		return false
	}
	return true
}

// createRootDiskSnapshot takes a snapshot of a stopped VM's root disk, under the VM's lock so the VM cannot
// start, be reverted or be deleted between the checks and the snapshot.
func createRootDiskSnapshot(w http.ResponseWriter, r *http.Request, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, projectID string, name string, vmID string) {
	unlock, ok := lockVM(w, r, locks, projectID, vmID)
	if !ok {
		return
	}
	defer unlock()
	s, ok := takeRootDiskSnapshot(w, r, store, provisioner, reader, locks, projectID, name, vmID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": withSnapshotState(r.Context(), r.Context(), store, reader, []domain.Snapshot{s})[0]})
}

// takeRootDiskSnapshot snapshots a stopped VM's root disk, or writes why not and returns false. A snapshot the
// cluster refuses is removed again. The caller holds the VM's lock.
func takeRootDiskSnapshot(w http.ResponseWriter, r *http.Request, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, projectID, name, vmID string) (domain.Snapshot, bool) {
	vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
	if err != nil {
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
		return domain.Snapshot{}, false
	}
	if refuseOtherVM(w, r, "vmCreatedAt", vm) || !refuseWhileVMReverting(w, vm) || !refuseUnlessHalted(w, r, reader, vm) || !refuseUnlessRootDiskReady(w, r, reader, vm) {
		return domain.Snapshot{}, false
	}
	unlockNew, ok := takeLock(w, r, locks, newSnapshotLock(projectID, name))
	if !ok {
		return domain.Snapshot{}, false
	}
	defer unlockNew()
	s, err := store.CreateRootDiskSnapshot(r.Context(), projectID, name, vm)
	if err != nil {
		writeSnapshotError(w, err)
		return domain.Snapshot{}, false
	}
	if err := provisioner.CreateSnapshot(r.Context(), s); err != nil {
		log.Printf("provision snapshot %s: %v", s.ID, err)
		removeFailedSnapshot(r.Context(), store, provisioner, s)
		writeError(w, http.StatusBadGateway, "SNAPSHOT_PROVISION_FAILED", "failed to create the snapshot in the cluster")
		return domain.Snapshot{}, false
	}
	return s, true
}

// registerVMRevertRoutes serves reverting a stopped VM's root disk to one of its snapshots, the way volumes
// are reverted: a new disk is made from the snapshot beside the old one, and reading the VM later moves the
// VM onto it once it is ready, or ends the revert and keeps the old disk if it failed. Revert takes the VM's
// lock and then the snapshot's.
func registerVMRevertRoutes(router chi.Router, store Store, provisioner Provisioner, snapshots SnapshotStateReader, locks *vpcLocks) {
	const base = "/api/v1/projects/{projectID}/vms/{vmID}/revert"

	router.Post(base, func(w http.ResponseWriter, r *http.Request) {
		if snapshots == nil {
			writeError(w, http.StatusServiceUnavailable, "SNAPSHOTS_UNAVAILABLE", "this cluster does not support snapshots")
			return
		}
		var request struct {
			SnapshotID string `json:"snapshotId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.SnapshotID == "" {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must name the snapshot to revert to")
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlock, ok := lockVM(w, r, locks, projectID, vmID)
		if !ok {
			return
		}
		defer unlock()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseOtherVM(w, r, "createdAt", vm) {
			return
		}
		unlockSnap, ok := takeLock(w, r, locks, snapshotLock(projectID, request.SnapshotID))
		if !ok {
			return
		}
		defer unlockSnap()
		s, err := store.GetSnapshot(r.Context(), projectID, request.SnapshotID)
		if err != nil {
			writeSnapshotError(w, err)
			return
		}
		if s.Source != domain.SnapshotSourceRootDisk || s.VMID != vm.ID {
			writeError(w, http.StatusBadRequest, "SNAPSHOT_OF_OTHER_VM", "a virtual machine reverts only to snapshots of its own root disk")
			return
		}
		auditDetail(w, "snapshot:"+detailName(s.Name))
		if !refuseWhileVMReverting(w, vm) || !refuseUnlessHalted(w, r, snapshots, vm) || !refuseUnlessRootDiskReady(w, r, snapshots, vm) {
			return
		}
		// A snapshot still copying the root disk, or failed and maybe still copying, reads the disk the
		// revert would remove.
		if !refuseWhileRootSnapshotting(w, r, store, snapshots, vm) {
			return
		}
		ready, err := snapshotReady(r.Context(), store, snapshots, s)
		if err != nil {
			log.Printf("read snapshot %s: %v", s.ID, err)
			writeError(w, http.StatusServiceUnavailable, "SNAPSHOT_STATE_UNKNOWN", "could not tell whether the snapshot is ready; try again")
			return
		}
		if !ready {
			writeError(w, http.StatusConflict, "SNAPSHOT_NOT_READY", "the snapshot is not ready")
			return
		}
		clusterErr := error(nil)
		vm, err = store.StartVMRevert(r.Context(), projectID, vmID, s.ID, func(cur domain.VirtualMachine) error {
			clusterErr = provisioner.CreateRootRevertDisk(r.Context(), cur)
			return clusterErr
		})
		if err != nil {
			if errors.Is(clusterErr, kubevirt.ErrMadeElsewhere) {
				log.Printf("revert VM %s to %s: %v", vmID, s.ID, err)
				writeError(w, http.StatusConflict, "REVERT_DISK_IN_THE_WAY", diskInTheWay)
				return
			}
			if clusterErr != nil {
				log.Printf("revert VM %s to %s: %v", vmID, s.ID, err)
				writeError(w, http.StatusBadGateway, "REVERT_FAILED", "the cluster could not start making the virtual machine's new root disk")
				return
			}
			if errors.Is(err, storepkg.ErrVMReverting) {
				writeError(w, http.StatusConflict, "VM_REVERTING", "the virtual machine's root disk is being reverted to a snapshot")
				return
			}
			if errors.Is(err, storepkg.ErrBackupInProgress) {
				writeError(w, http.StatusConflict, "BACKUP_IN_PROGRESS", err.Error())
				return
			}
			log.Printf("revert VM %s to %s: %v", vmID, s.ID, err)
			writeError(w, http.StatusInternalServerError, "REVERT_FAILED", "failed to start the revert")
			return
		}
		vm.Status = vmReverting
		writeJSON(w, http.StatusAccepted, map[string]any{"data": vm})
	})

	router.Delete(base, func(w http.ResponseWriter, r *http.Request) {
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlock, ok := lockVM(w, r, locks, projectID, vmID)
		if !ok {
			return
		}
		defer unlock()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseOtherVM(w, r, "createdAt", vm) {
			return
		}
		if vm.RevertingTo == "" {
			writeError(w, http.StatusConflict, "VM_NOT_REVERTING", "the virtual machine is not being reverted")
			return
		}
		// A finish that moved the VM onto the new disk but could not record it leaves the VM using that
		// disk; point it back before removing the disk. A VM gone from the cluster uses no disk.
		if err := provisioner.UseRootDisk(r.Context(), vm, vm.RootDiskGeneration); err != nil && !errors.Is(err, kubevirt.ErrVirtualMachineNotFound) {
			log.Printf("cancel revert of %s: keep root disk %d: %v", vmID, vm.RootDiskGeneration, err)
			writeError(w, http.StatusBadGateway, "REVERT_CANCEL_FAILED", "the cluster could not keep the virtual machine on its disk; try again")
			return
		}
		if err := provisioner.DeleteRootDisk(r.Context(), vm, vm.RevertDisk); err != nil {
			log.Printf("cancel revert of %s: %v", vmID, err)
			writeError(w, http.StatusBadGateway, "REVERT_CANCEL_FAILED", "the cluster could not remove the new disk; try again")
			return
		}
		if err := store.EndVMRevert(r.Context(), projectID, vmID, vm.RevertDisk, ""); err != nil {
			log.Printf("cancel revert of %s: %v", vmID, err)
			writeError(w, http.StatusInternalServerError, "REVERT_CANCEL_FAILED", "failed to end the revert")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// settleVMReverts reads the VMs' root disks until ctx ends, finishes the reverts whose new disk is ready, ends the ones
// whose new disk failed and removes stale disks. It returns the VMs, read again if any changed. A state that was not
// read settles nothing.
func settleVMReverts(ctx context.Context, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, projectID string, vms []domain.VirtualMachine) []domain.VirtualMachine {
	if reader == nil || len(vms) == 0 {
		return vms
	}
	states, err := reader.RootDiskStates(ctx, vms)
	if err != nil {
		log.Printf("read root disk states: %v", err)
		fullLookOf(ctx).couldNotRead(fmt.Errorf("read root disk states: %w", err))
		return vms
	}
	wait, cancel := context.WithTimeout(ctx, settleWait)
	defer cancel()
	for i, vm := range vms {
		st := states[vm.ID]
		reverted := vm.RevertingTo != "" && (st.Revert == kubevirt.RevertSucceeded || st.Revert == kubevirt.RevertFailed)
		if !reverted && len(st.StaleDisks) == 0 {
			continue
		}
		if settle(wait, locks, vmLock(projectID, vm.ID), func(ctx context.Context) (bool, error) {
			// The revert first: a stale disk that does not go must not hold it up.
			done, err := false, error(nil)
			if reverted {
				done, err = settleVMRevert(ctx, store, provisioner, locks, projectID, vm, st)
			}
			if len(st.StaleDisks) > 0 {
				err = errors.Join(err, removeStaleRootDisks(ctx, store, provisioner, locks, projectID, vm, st.StaleDisks))
			}
			return done, err
		}) {
			if cur, err := store.GetVirtualMachine(ctx, projectID, vm.ID); err == nil {
				cur.Status = vm.Status
				vms[i] = cur
			}
		}
	}
	return vms
}

// removeStaleRootDisks removes root disks the VM neither uses nor is making, reading the VM again under its
// lock as every root disk is made under it. One made anew under the same name has the ID of the VM that was read, but
// not its disks.
func removeStaleRootDisks(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, read domain.VirtualMachine, stale []int) error {
	unlock, err := locks.lock(ctx, vmLock(projectID, read.ID))
	if err != nil {
		return fmt.Errorf("wait for VM %s: %w", read.ID, err)
	}
	defer unlock()
	vm, err := store.GetVirtualMachine(ctx, projectID, read.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && !vm.CreatedAt.Equal(read.CreatedAt) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read VM %s: %w", read.ID, err)
	}
	var errs []error
	for _, generation := range stale {
		// A disk numbered past what the database knows came after it, as after a restored backup.
		if generation == vm.RootDiskGeneration || (vm.RevertingTo != "" && generation == vm.RevertDisk) || generation > max(vm.RootDiskGeneration, vm.RevertDisk) {
			continue
		}
		if err := provisioner.DeleteRootDisk(ctx, vm, generation); err != nil {
			errs = append(errs, fmt.Errorf("remove VM %s's stale root disk %d: %w", vm.ID, generation, err))
		}
	}
	return errors.Join(errs...)
}

func settleVMRevert(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, read domain.VirtualMachine, st kubevirt.RootDiskState) (bool, error) {
	unlock, err := locks.lock(ctx, vmLock(projectID, read.ID))
	if err != nil {
		return false, fmt.Errorf("wait for VM %s: %w", read.ID, err)
	}
	defer unlock()
	// The state was read for this attempt; a cancel or another read may have ended it meanwhile, or the VM may have
	// been made anew under the same name, which gives it the same ID.
	vm, err := store.GetVirtualMachine(ctx, projectID, read.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && (!vm.CreatedAt.Equal(read.CreatedAt) || vm.RevertingTo == "" || vm.RevertDisk != read.RevertDisk) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read VM %s: %w", read.ID, err)
	}
	if st.Revert == kubevirt.RevertSucceeded {
		// The VM goes onto the new disk before the record says so: if this fails nothing changed, and the
		// next read tries again.
		if err := provisioner.UseRootDisk(ctx, vm, vm.RevertDisk); err != nil {
			return false, fmt.Errorf("move VM %s onto root disk %d: %w", vm.ID, vm.RevertDisk, err)
		}
		old, err := store.FinishVMRevert(ctx, projectID, vm.ID, vm.RevertDisk)
		if err != nil {
			return false, fmt.Errorf("finish revert of %s: %w", vm.ID, err)
		}
		// If this fails, the old disk is found stale on a later read.
		if err := provisioner.DeleteRootDisk(ctx, old, old.RootDiskGeneration); err != nil {
			return true, fmt.Errorf("remove VM %s's old root disk %d: %w", vm.ID, old.RootDiskGeneration, err)
		}
		return true, nil
	}
	message := st.Message
	if message == "" {
		message = "the cluster could not make the new disk"
	}
	if err := store.EndVMRevert(ctx, projectID, vm.ID, vm.RevertDisk, message); err != nil {
		return false, fmt.Errorf("end failed revert of %s: %w", vm.ID, err)
	}
	if err := provisioner.DeleteRootDisk(ctx, vm, vm.RevertDisk); err != nil {
		return true, fmt.Errorf("remove failed revert disk of %s: %w", vm.ID, err)
	}
	return true, nil
}
