package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// registerVMRestoreRoutes serves the making of VMs from VM backups: a new VM, stopped, whose disks the backup line
// fills; and the cancel of that, and the keeping of one held afterwards.
func registerVMRestoreRoutes(router chi.Router, deps Dependencies, store Store, provisioner Provisioner, networkProvisioner NetworkProvisioner,
	locks, vmLocks *vpcLocks) {
	const vmBase = "/api/v1/projects/{projectID}/vms/{vmID}/restore"
	backups := deps.Backups
	if backups == nil {
		off := func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "BACKUPS_UNAVAILABLE", "this cloud has no backup store")
		}
		router.Post("/api/v1/projects/{projectID}/backups/{backupID}/vms", off)
		router.Post(vmBase+"/cancel", off)
		router.Post(vmBase+"/accept", off)
		return
	}

	router.Post("/api/v1/projects/{projectID}/backups/{backupID}/vms", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Name             string   `json:"name"`
			SubnetID         string   `json:"subnetId"`
			PrivateIP        string   `json:"privateIp"`
			SecurityGroupIDs []string `json:"securityGroupIds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		input := domain.RestoreVMInput{Name: strings.TrimSpace(request.Name), SubnetID: strings.TrimSpace(request.SubnetID),
			PrivateIP: strings.TrimSpace(request.PrivateIP), SecurityGroupIDs: request.SecurityGroupIDs}
		if !checkVMNetwork(w, deps, input.SubnetID, input.PrivateIP) {
			return
		}
		projectID := chi.URLParam(r, "projectID")
		b, err := backups.Store.GetBackup(r.Context(), projectID, chi.URLParam(r, "backupID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		unlockVM, ok := lockVM(w, r, vmLocks, projectID, storepkg.VirtualMachineID(projectID, input.Name))
		if !ok {
			return
		}
		defer unlockVM()
		unlockVPC, releaseIP, ok := holdVMNetwork(w, r, deps, store, networkProvisioner, locks, projectID, input.SubnetID, input.PrivateIP)
		if !ok {
			return
		}
		defer unlockVPC()
		// From here on what is made must be finished or failed, also when the client leaves meanwhile.
		ctx := context.WithoutCancel(r.Context())
		plan, err := backups.Store.CreateVMFromBackup(ctx, projectID, input, b)
		if err != nil {
			if !errors.Is(err, storepkg.ErrPrivateIPTaken) { // then it is another VM's
				releaseIP()
			}
			writeVMRestoreError(w, err)
			return
		}
		if plan.Subnet != nil && deps.VPCDNS {
			_, err := store.GetVPCDNS(ctx, plan.Subnet.NetworkID)
			plan.VPCDNS = err == nil
		}
		// Blank disks of the backed-up sizes, and the VM stopped, which the line fills in its turn.
		made := func() error {
			for _, v := range plan.Volumes {
				if err := provisioner.CreateVolume(ctx, v); err != nil {
					return err
				}
			}
			return provisioner.CreateVirtualMachine(ctx, plan)
		}
		if err := made(); err != nil {
			log.Printf("provision virtual machine %s from backup %s: %v", plan.VirtualMachine.ID, b.ID, err)
			// It is left, failed, for its owner to delete with what was made of it.
			auditDetail(w, "vm:"+detailName(plan.VirtualMachine.Name))
			if ferr := backups.Store.FailQueuedVMRestore(ctx, plan.VirtualMachine.ID, "it could not be made in the cluster"); ferr != nil {
				log.Printf("fail restore of %s: %v", plan.VirtualMachine.ID, ferr)
			}
			writeError(w, http.StatusBadGateway, "VM_PROVISION_FAILED", "failed to provision virtual machine")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": plan.VirtualMachine})
	})

	// Cancel stops the filling of a VM's disks from its backup. One still waiting fails as cancelled at once; one being
	// filled does once the line has stopped its pod. Either is then deleted like any VM, its disks with it.
	router.Post(vmBase+"/cancel", func(w http.ResponseWriter, r *http.Request) {
		unlock, ok := lockVM(w, r, vmLocks, chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if !ok {
			return
		}
		defer unlock()
		vm, err := backups.Store.CancelVMRestore(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if err != nil {
			writeVMRestoreError(w, err)
			return
		}
		if vm.RestoreState != domain.RestoreQueued {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if err := backups.Store.FailQueuedVMRestore(r.Context(), vm.ID, storepkg.RestoreCancelled); err != nil {
			writeVMRestoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// Accept keeps a held VM as it is, for its owner who has looked at what is on its disks.
	router.Post(vmBase+"/accept", func(w http.ResponseWriter, r *http.Request) {
		unlock, ok := lockVM(w, r, vmLocks, chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if !ok {
			return
		}
		defer unlock()
		vm, err := backups.Store.AcceptVMRestore(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if errors.Is(err, storepkg.ErrVMRestoring) {
			writeError(w, http.StatusConflict, "RESTORE_NOT_HELD", "only a virtual machine held after its restore can be kept as it is")
			return
		}
		if err != nil {
			writeVMRestoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": vm})
	})
}

func writeVMRestoreError(w http.ResponseWriter, err error) {
	switch {
	case writeQuotaError(w, err):
	case errors.Is(err, storepkg.ErrRestoredVMNameInvalid):
		writeError(w, http.StatusBadRequest, "INVALID_VM_NAME", err.Error())
	case errors.Is(err, storepkg.ErrVirtualMachineNameTaken):
		writeError(w, http.StatusConflict, "VM_NAME_TAKEN", "a virtual machine with this name already exists")
	case errors.Is(err, storepkg.ErrBackupNotVM):
		writeError(w, http.StatusBadRequest, "BACKUP_NOT_VM", err.Error())
	case errors.Is(err, storepkg.ErrBackupImageGone):
		writeError(w, http.StatusConflict, "BACKUP_IMAGE_GONE", err.Error())
	case errors.Is(err, storepkg.ErrNotFound) && !errors.Is(err, storepkg.ErrBackupNotFound):
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
	case errors.Is(err, storepkg.ErrRestoreNotRunning):
		writeError(w, http.StatusConflict, "RESTORE_NOT_RUNNING", "the virtual machine is not being made from its backup now")
	case errors.Is(err, storepkg.ErrPrivateIPTaken):
		errPrivateIPInUse.write(w)
	case errors.Is(err, storepkg.ErrSecurityGroupUnknown):
		writeError(w, http.StatusBadRequest, "INVALID_SECURITY_GROUP", "securityGroupIds must be security groups in the vpc of subnetId")
	default:
		writeBackupError(w, err)
	}
}
