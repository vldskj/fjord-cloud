package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VolumeStateReader works out volumes' status from the cluster, keyed by volume ID.
type VolumeStateReader interface {
	VolumeStates(ctx context.Context, volumes []domain.Volume) (map[string]kubevirt.VolumeState, error)
}

// withVolumeState fills in status and the guest device path. Without a reader, or when the cluster cannot be
// read within statusReadTimeout, an attached volume is in use and a detached one available, and a cluster that could
// not be read is said to have been so.
func withVolumeState(ctx context.Context, reader VolumeStateReader, volumes []domain.Volume) []domain.Volume {
	if reader == nil {
		return applyVolumeStates(volumes, nil)
	}
	states, err := readVolumeStates(ctx, reader, volumes)
	if err != nil {
		log.Printf("read volume states: %v", err)
		return stateUnread(applyVolumeStates(volumes, nil))
	}
	return applyVolumeStates(volumes, states)
}

// readVolumeStates reads volumes' states for a list or a look at one, within statusReadTimeout: a cluster that does
// not answer costs the states, not the answer.
func readVolumeStates(ctx context.Context, reader VolumeStateReader, volumes []domain.Volume) (map[string]kubevirt.VolumeState, error) {
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	return reader.VolumeStates(ctx, volumes)
}

// stateUnread marks volumes whose states could not be read.
func stateUnread(volumes []domain.Volume) []domain.Volume {
	for i := range volumes {
		volumes[i].StateUnread = true
	}
	return volumes
}

// newVolume is a volume a request has just made, with its state; unlike a look, the request sets no limit for it.
func newVolume(ctx context.Context, reader VolumeStateReader, v domain.Volume) domain.Volume {
	if reader == nil {
		return applyVolumeStates([]domain.Volume{v}, nil)[0]
	}
	states, err := reader.VolumeStates(ctx, []domain.Volume{v})
	if err != nil {
		log.Printf("read the state of volume %s: %v", v.ID, err)
	}
	return applyVolumeStates([]domain.Volume{v}, states)[0]
}

// stateToChangeTimeout bounds the read of the state of a volume a request is to change: longer than a list's, since
// the request is refused without it, but not without end, so that a cluster that does not answer holds no request.
var stateToChangeTimeout = 10 * time.Second

// volumeStateToChange reads the state of a volume a request is to change. When the cluster cannot say, the volume
// would pass for one in the state the store alone implies, available if detached; so the request is answered 503
// and false returned.
func volumeStateToChange(ctx context.Context, w http.ResponseWriter, reader VolumeStateReader, v domain.Volume) (domain.Volume, bool) {
	var states map[string]kubevirt.VolumeState
	if reader != nil {
		var err error
		read, cancel := context.WithTimeout(ctx, stateToChangeTimeout)
		states, err = reader.VolumeStates(read, []domain.Volume{v})
		cancel()
		if err != nil {
			log.Printf("read the state of volume %s: %v", v.ID, err)
			writeError(w, http.StatusServiceUnavailable, "VOLUME_STATE_UNAVAILABLE", "the volume's state could not be read from the cluster; try again")
			return v, false
		}
	}
	return applyVolumeStates([]domain.Volume{v}, states)[0], true
}

// applyVolumeStates fills in volumes' statuses from states already read; volumes missing from states get
// the status the store alone implies.
func applyVolumeStates(volumes []domain.Volume, states map[string]kubevirt.VolumeState) []domain.Volume {
	for i := range volumes {
		v := &volumes[i]
		if st, ok := states[v.ID]; ok {
			v.Status, v.StatusMessage = st.Status, st.Message
			v.Growing, v.GrowMessage, v.GrowthUnread = st.Growing, st.GrowMessage, st.GrowthUnread
		} else if v.RevertingTo != "" {
			v.Status = kubevirt.VolumeReverting
		} else if v.VMID != "" {
			v.Status = kubevirt.VolumeInUse
		} else {
			v.Status = kubevirt.VolumeAvailable
		}
		switch v.RestoreState {
		case "":
		// Why the restore failed or is held is in restoreError and restoreReason, not in the status.
		case domain.RestoreFailed:
			v.Status, v.StatusMessage = kubevirt.VolumeFailed, "could not be made from its backup"
		case domain.RestoreHeld:
			// One whose disk the cluster has in use says so, and is not deleted; restoreState still tells it is held.
			if deletable(v.Status) {
				v.Status, v.StatusMessage = volumeHeld, ""
			}
		default:
			// The disk is there, blank or half written, and is not to be used until the line has filled it.
			v.Status, v.StatusMessage = volumeRestoring, ""
		}
		if v.VMID != "" {
			v.DevicePath = kubevirt.VolumeDevicePath(v.ID)
		}
	}
	return volumes
}

// checkNewVolumes vets the volumes a VM create request asks for before anything is made.
func checkNewVolumes(volumes []domain.CreateVolumeInput) error {
	if len(volumes) > domain.MaxVolumesPerVM {
		return fmt.Errorf("at most %d volumes", domain.MaxVolumesPerVM)
	}
	seen := map[string]bool{}
	for _, v := range volumes {
		if err := storepkg.ValidateVolumeInput(v); err != nil {
			return fmt.Errorf("volume %q: %w", v.Name, err)
		}
		if v.SnapshotID != "" {
			return fmt.Errorf("volume %q: a new virtual machine's volumes start blank; make volumes from snapshots on their own", v.Name)
		}
		name := strings.TrimSpace(v.Name)
		if seen[name] {
			return fmt.Errorf("volume %q is listed twice", name)
		}
		seen[name] = true
	}
	return nil
}

// removeFailed undoes a volume or snapshot the cluster refused, or may have made without saying so. The record stays
// when the cluster cannot be asked to delete it.
func removeFailed(ctx context.Context, what string, remove func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	if err := remove(ctx); err != nil {
		log.Printf("roll back %s: %v", what, err)
	}
}

func removeFailedVolume(ctx context.Context, store Store, provisioner Provisioner, v domain.Volume) {
	removeFailed(ctx, "volume "+v.ID, func(ctx context.Context) error { return deleteVolume(ctx, store, provisioner, v.ProjectID, v.ID) })
}

func removeFailedSnapshot(ctx context.Context, store Store, provisioner Provisioner, s domain.Snapshot) {
	removeFailed(ctx, "snapshot "+s.ID, func(ctx context.Context) error { return deleteSnapshot(ctx, store, provisioner, s.ProjectID, s.ID) })
}

// deleteVolume and deleteSnapshot give the cluster changeTimeout. It only takes the requests in that time; the disks go
// later. When it does not, the record stays, and the deletion can be asked for again.
func deleteVolume(ctx context.Context, store Store, provisioner Provisioner, projectID, id string) error {
	return store.DeleteVolume(ctx, projectID, id, func(v domain.Volume) error {
		ctx, cancel := context.WithTimeout(ctx, changeTimeout)
		defer cancel()
		return provisioner.DeleteVolume(ctx, v)
	})
}

func deleteSnapshot(ctx context.Context, store Store, provisioner Provisioner, projectID, id string) error {
	return store.DeleteSnapshot(ctx, projectID, id, func(s domain.Snapshot) error {
		ctx, cancel := context.WithTimeout(ctx, changeTimeout)
		defer cancel()
		return provisioner.DeleteSnapshot(ctx, s)
	})
}

// createVolume records a volume and creates it in the cluster, removing the record if the cluster refuses.
// The int is the HTTP status for the error.
func createVolume(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, in domain.CreateVolumeInput) (domain.Volume, int, error) {
	unlock, err := locks.lock(ctx, newVolumeLock(projectID, in.Name))
	if err != nil {
		return domain.Volume{}, 0, err
	}
	defer unlock()
	v, err := store.CreateVolume(ctx, projectID, in)
	if err != nil {
		return domain.Volume{}, 0, err
	}
	if err := provisioner.CreateVolume(ctx, v); err != nil {
		log.Printf("provision volume %s: %v", v.ID, err)
		removeFailedVolume(ctx, store, provisioner, v)
		return domain.Volume{}, http.StatusBadGateway, errVolumeProvision
	}
	return v, 0, nil
}

var errVolumeProvision = errors.New("failed to create the volume in the cluster")

// createVolumes creates several volumes, removing the ones already made if one fails.
func createVolumes(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, inputs []domain.CreateVolumeInput) ([]domain.Volume, int, error) {
	var made []domain.Volume
	for _, in := range inputs {
		v, code, err := createVolume(ctx, store, provisioner, locks, projectID, in)
		if err != nil {
			removeVolumes(ctx, store, provisioner, made)
			return nil, code, err
		}
		made = append(made, v)
	}
	return made, 0, nil
}

// removeVolumes undoes the new volumes of a VM that is not made, in changeTimeout for all: the VM and its VPC are locked
// meanwhile. One the cluster did not delete in time stays, detached.
func removeVolumes(ctx context.Context, store Store, provisioner Provisioner, volumes []domain.Volume) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	for _, v := range volumes {
		if err := store.DetachVolume(ctx, v.ProjectID, v.ID); err != nil {
			log.Printf("roll back volume %s: detach: %v", v.ID, err)
		}
	}
	for _, v := range volumes {
		if err := deleteVolume(ctx, store, provisioner, v.ProjectID, v.ID); err != nil {
			log.Printf("roll back volume %s: %v", v.ID, err)
		}
	}
}

// writeClusterBusy answers a deletion that found no room beside the others, and tells whether err was that.
func writeClusterBusy(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, storepkg.ErrClusterBusy) {
		return false
	}
	writeError(w, http.StatusServiceUnavailable, "CLUSTER_BUSY", "too many deletions wait for the cluster; try again shortly")
	return true
}

// writeVolumeError answers a volume store error, or err with status code when code is set.
func writeVolumeError(w http.ResponseWriter, code int, err error) {
	switch {
	case writeQuotaError(w, err):
	case code != 0:
		writeError(w, code, "VOLUME_PROVISION_FAILED", err.Error())
	case errors.Is(err, storepkg.ErrVolumeNameInvalid):
		writeError(w, http.StatusBadRequest, "INVALID_VOLUME_NAME", err.Error())
	case errors.Is(err, storepkg.ErrVolumeNotLarger):
		writeError(w, http.StatusBadRequest, "VOLUME_SIZE_NOT_LARGER", err.Error())
	case errors.Is(err, storepkg.ErrVolumeSizeOutOfRange):
		writeError(w, http.StatusBadRequest, "VOLUME_SIZE_OUT_OF_RANGE", err.Error())
	case errors.Is(err, storepkg.ErrVolumeNameTaken):
		writeError(w, http.StatusConflict, "VOLUME_NAME_TAKEN", err.Error())
	case errors.Is(err, storepkg.ErrVolumeNotFound):
		writeError(w, http.StatusNotFound, "VOLUME_NOT_FOUND", "volume was not found")
	case errors.Is(err, storepkg.ErrNotFound):
		writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
	case errors.Is(err, storepkg.ErrVolumeAttached):
		writeError(w, http.StatusConflict, "VOLUME_ATTACHED", "detach the volume before deleting it")
	case errors.Is(err, storepkg.ErrVolumeReverting):
		writeError(w, http.StatusConflict, "VOLUME_REVERTING", "the volume is being reverted to a snapshot")
	case errors.Is(err, storepkg.ErrBackupInProgress) && err != storepkg.ErrBackupInProgress:
		// One of a VM, which names the backup.
		writeError(w, http.StatusConflict, "BACKUP_IN_PROGRESS", err.Error())
	case errors.Is(err, storepkg.ErrBackupInProgress):
		writeError(w, http.StatusConflict, "BACKUP_IN_PROGRESS", "a backup of the volume waits or is being made; wait for it, or cancel it")
	case errors.Is(err, storepkg.ErrVMReverting):
		writeError(w, http.StatusConflict, "VM_REVERTING", err.Error())
	case errors.Is(err, storepkg.ErrVMRestoring):
		writeError(w, http.StatusConflict, "VM_RESTORING", err.Error())
	case errors.Is(err, storepkg.ErrVolumeRestoring):
		writeError(w, http.StatusConflict, "VOLUME_RESTORING", "the volume is still being made from its backup")
	case errors.Is(err, storepkg.ErrVolumeOtherVM):
		writeError(w, http.StatusConflict, "VOLUME_ATTACHED_ELSEWHERE", err.Error())
	case errors.Is(err, storepkg.ErrVolumeLimitReached):
		writeError(w, http.StatusConflict, "VOLUME_LIMIT_REACHED", err.Error())
	default:
		log.Printf("volume request: %v", err)
		writeError(w, http.StatusInternalServerError, "VOLUME_REQUEST_FAILED", "failed to handle the volume request")
	}
}

// attachVolume attaches a volume that is available, in the store and then the cluster; if the cluster
// refuses, the store goes back to detached.
func attachVolume(ctx context.Context, w http.ResponseWriter, store Store, provisioner Provisioner, reader VolumeStateReader, v domain.Volume, vmID string) bool {
	if v.VMID == vmID {
		// Recorded on this VM, it may still be missing from the VM itself, as after an undo that failed. The cluster
		// leaves a volume the VM has as it is.
		if err := provisioner.AttachVolume(ctx, vmID, v); err != nil {
			log.Printf("attach volume %s to %s again: %v", v.ID, vmID, err)
			writeError(w, http.StatusBadGateway, "VOLUME_ATTACH_FAILED", "failed to attach the volume in the cluster")
			return false
		}
		return true
	}
	state, ok := volumeStateToChange(ctx, w, reader, v)
	if !ok {
		return false
	}
	if v.VMID == "" && state.Status != kubevirt.VolumeAvailable {
		writeError(w, http.StatusConflict, "VOLUME_NOT_AVAILABLE", "only an available volume can be attached; it is "+state.Status)
		return false
	}
	if err := store.AttachVolume(ctx, v.ProjectID, v.ID, vmID); err != nil {
		writeVolumeError(w, 0, err)
		return false
	}
	if err := provisioner.AttachVolume(ctx, vmID, v); err != nil {
		log.Printf("attach volume %s to %s: %v", v.ID, vmID, err)
		undoAttach(ctx, store, provisioner, v, vmID)
		writeError(w, http.StatusBadGateway, "VOLUME_ATTACH_FAILED", "failed to attach the volume in the cluster")
		return false
	}
	return true
}

// undoAttach takes back an attach the cluster answered with an error, which may have changed the VM all the same.
// Recorded as not attached while it is in the VM, the volume could go to another VM as well; so it is taken out of
// the VM first, and stays recorded as attached if that fails.
func undoAttach(ctx context.Context, store Store, provisioner Provisioner, v domain.Volume, vmID string) {
	if err := provisioner.DetachVolume(ctx, vmID, v.ID); err != nil {
		log.Printf("roll back attach of %s: take it out of %s: %v; it stays attached", v.ID, vmID, err)
		return
	}
	if err := store.DetachVolume(ctx, v.ProjectID, v.ID); err != nil {
		log.Printf("roll back attach of %s: %v", v.ID, err)
	}
}

// lockVM takes the VM's lock for a volume change, or answers the request and returns false when the client
// went away while waiting.
func lockVM(w http.ResponseWriter, r *http.Request, vmLocks *vpcLocks, projectID, vmID string) (func(), bool) {
	return takeLock(w, r, vmLocks, vmLock(projectID, vmID))
}

// briefWait is how long lockVMBriefly waits. Tests change it.
var briefWait = 5 * time.Second

// lockVMBriefly is lockVM for what stops a VM. A change goes on without its client, so one that waited long would turn
// the VM off when nobody expects it any more; and forcing a VM off is the way out when the other change is stuck.
func lockVMBriefly(w http.ResponseWriter, r *http.Request, vmLocks *vpcLocks, projectID, vmID string) (func(), bool) {
	wait, cancel := context.WithTimeout(r.Context(), briefWait)
	defer cancel()
	unlock, err := vmLocks.lock(wait, vmLock(projectID, vmID))
	if err != nil {
		writeError(w, http.StatusConflict, "VM_BUSY", "another change of the virtual machine is under way; try again")
		return nil, false
	}
	return unlock, true
}

// registerVolumeRoutes serves volumes. Attach, detach and VM delete hold the VM's lock across their store
// and cluster steps, so two requests for one VM cannot interleave and leave the store and the VM spec
// disagreeing about which volumes are attached.
func registerVolumeRoutes(router chi.Router, store Store, provisioner Provisioner, reader VolumeStateReader, snapshots SnapshotStateReader, moves *VMMoves, vmLocks *vpcLocks) {
	const base = "/api/v1/projects/{projectID}/volumes"

	router.Get(base, func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		volumes, err := store.ListVolumes(r.Context(), projectID)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		// One limit for all that is read of the cluster here.
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		states, read, changed := settleReverts(ctx, store, provisioner, reader, vmLocks, projectID, volumes)
		if changed {
			if volumes, err = store.ListVolumes(r.Context(), projectID); err != nil {
				writeVolumeError(w, 0, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": withVolumeState(ctx, reader, volumes)})
			return
		}
		volumes = applyVolumeStates(volumes, states)
		if !read {
			volumes = stateUnread(volumes)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": volumes})
	})

	router.Get(base+"/{volumeID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		v, err := store.GetVolume(r.Context(), projectID, chi.URLParam(r, "volumeID"))
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		// One limit for all that is read of the cluster here.
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		states, read, changed := settleReverts(ctx, store, provisioner, reader, vmLocks, projectID, []domain.Volume{v})
		if changed {
			if v, err = store.GetVolume(r.Context(), projectID, v.ID); err != nil {
				writeVolumeError(w, 0, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": moves.tell(r.Context(), withVolumeState(ctx, reader, []domain.Volume{v})[0])})
			return
		}
		one := applyVolumeStates([]domain.Volume{v}, states)
		if !read {
			one = stateUnread(one)
		}
		// The move is read from the database, so a slow cluster does not keep it from being told.
		writeJSON(w, http.StatusOK, map[string]any{"data": moves.tell(r.Context(), one[0])})
	})

	router.Post(base, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			domain.CreateVolumeInput
			VMID string `json:"vmId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		if request.VMID != "" {
			vm, err := store.GetVirtualMachine(r.Context(), projectID, request.VMID)
			if err != nil {
				writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
				return
			}
			if refuseOtherVM(w, r, "vmCreatedAt", vm) {
				return
			}
			// Without the lock a move can still begin after this, so it is asked again below; but one that goes on
			// already leaves no volume behind that is attached to nothing.
			if !moves.refuse(w, r, vm.ID) {
				return
			}
			auditDetail(w, "vm:"+detailName(vm.Name))
			// Not made when the VM would not take it, by the attach's own rules; they are asked again below.
			if !refuseWhileVMDeleting(w, vm) || !refuseWhileVMBackedUp(w, r, store, vm) {
				return
			}
			if attached, err := store.ListVolumesOfVM(r.Context(), projectID, vm.ID); err != nil {
				writeVolumeError(w, 0, err)
				return
			} else if len(attached) >= domain.MaxVolumesPerVM {
				writeVolumeError(w, 0, storepkg.ErrVolumeLimitReached)
				return
			}
		}
		var v domain.Volume
		if request.SnapshotID != "" {
			var ok bool
			if v, ok = createVolumeFromSnapshot(w, r, store, provisioner, snapshots, vmLocks, projectID, request.CreateVolumeInput); !ok {
				return
			}
		} else {
			var code int
			var err error
			if v, code, err = createVolume(r.Context(), store, provisioner, vmLocks, projectID, request.CreateVolumeInput); err != nil {
				writeVolumeError(w, code, err)
				return
			}
		}
		// It is there from here on, also when it cannot be attached.
		auditTarget(w, v.ID)
		auditName(w, v.Name)
		// A new volume is still being created, so it is attached without waiting for it to be available.
		if request.VMID != "" {
			// Refused from here on, as when the VM was backed up while the volume was made, the volume stays,
			// detached: it is not deleted, as it may be in use by now. The answer says so, with what refused it.
			var unlock func()
			if reason, why, refused := refusedWith(func(w http.ResponseWriter) (ok bool) {
				unlock, ok = lockVM(w, r, vmLocks, projectID, request.VMID)
				return ok
			}); refused {
				notAttached(w, v, reason, why)
				return
			}
			defer unlock()
			// Read it again under the lock: it may have been made again while the volume was made.
			vm, err := store.GetVirtualMachine(r.Context(), projectID, request.VMID)
			if err != nil {
				notAttached(w, v, "VM_NOT_FOUND", "the virtual machine is gone")
				return
			}
			if meant, _ := timeParam(w, r, "vmCreatedAt"); !meant.IsZero() && !meant.Equal(vm.CreatedAt) {
				writeError(w, http.StatusConflict, "VOLUME_VM_RECREATED", "the volume was created but not attached: "+storepkg.ErrRecreated.Error())
				return
			}
			if reason, why, refused := refusedWith(func(w http.ResponseWriter) bool {
				return refuseWhileVMDeleting(w, vm) && moves.refuse(w, r, vm.ID)
			}); refused {
				notAttached(w, v, reason, why)
				return
			}
			if err := store.AttachVolume(r.Context(), projectID, v.ID, request.VMID); err != nil {
				log.Printf("attach new volume %s to %s: %v", v.ID, request.VMID, err)
				reason, why := attachRefusal(err)
				notAttached(w, v, reason, why)
				return
			}
			if err := provisioner.AttachVolume(r.Context(), request.VMID, v); err != nil {
				log.Printf("attach new volume %s to %s: %v", v.ID, request.VMID, err)
				undoAttach(r.Context(), store, provisioner, v, request.VMID)
				notAttachedAs(w, http.StatusBadGateway, v, "VOLUME_ATTACH_FAILED", "the cluster could not attach it")
				return
			}
			v.VMID = request.VMID
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": newVolume(r.Context(), reader, v)})
	})

	router.Delete(base+"/{volumeID}", func(w http.ResponseWriter, r *http.Request) {
		unlockVolume, ok := takeLock(w, r, vmLocks, volumeLock(chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")))
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := store.GetVolume(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID"))
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if !refuseWhileSnapshotting(w, r, store, snapshots, v.ProjectID, []string{v.ID}) {
			return
		}
		unlockNew, ok := takeLock(w, r, vmLocks, newVolumeLock(v.ProjectID, v.Name))
		if !ok {
			return
		}
		defer unlockNew()
		// An attached volume is refused by the store below; a detached one only when the cluster is done with it.
		state, ok := volumeStateToChange(r.Context(), w, reader, v)
		if !ok {
			return
		}
		if v.VMID == "" && !deletable(state.Status) {
			why := state.Status
			if state.StatusMessage != "" {
				why += " (" + hideServers(state.StatusMessage) + ")"
			}
			writeError(w, http.StatusConflict, "VOLUME_BUSY", "the volume is "+why+"; delete it once it is available")
			return
		}
		provisioner.VolumeDisksUnknown(r.Context(), v)
		if err := deleteVolume(r.Context(), store, provisioner, v.ProjectID, v.ID); err != nil {
			if writeClusterBusy(w, err) {
				return
			}
			if !isStoreVolumeError(err) {
				log.Printf("delete volume %s: %v", chi.URLParam(r, "volumeID"), err)
				writeError(w, http.StatusBadGateway, "VOLUME_DELETE_FAILED", "failed to delete the volume in the cluster")
				return
			}
			writeVolumeError(w, 0, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	router.Post(base+"/{volumeID}/attach", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			VMID string `json:"vmId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.VMID == "" {
			writeError(w, http.StatusBadRequest, "INVALID_ATTACH_REQUEST", "vmId is required")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		unlock, ok := lockVM(w, r, vmLocks, projectID, request.VMID)
		if !ok {
			return
		}
		defer unlock()
		unlockVolume, ok := takeLock(w, r, vmLocks, volumeLock(projectID, chi.URLParam(r, "volumeID")))
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := store.GetVolume(r.Context(), projectID, chi.URLParam(r, "volumeID"))
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if v.VMID != request.VMID && !refuseWhileSnapshotting(w, r, store, snapshots, projectID, []string{v.ID}) {
			return
		}
		vm, err := store.GetVirtualMachine(r.Context(), projectID, request.VMID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseOtherVM(w, r, "vmCreatedAt", vm) {
			return
		}
		auditDetail(w, "vm:"+detailName(vm.Name))
		if v.VMID != "" && v.VMID != request.VMID {
			writeVolumeError(w, 0, storepkg.ErrVolumeOtherVM)
			return
		}
		if !moves.refuse(w, r, vm.ID) {
			return
		}
		if attachVolume(r.Context(), w, store, provisioner, reader, v, request.VMID) {
			w.WriteHeader(http.StatusNoContent)
		}
	})

	router.Post(base+"/{volumeID}/detach", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		v, err := store.GetVolume(r.Context(), projectID, chi.URLParam(r, "volumeID"))
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if v.VMID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		unlock, ok := lockVM(w, r, vmLocks, projectID, v.VMID)
		if !ok {
			return
		}
		defer unlock()
		unlockVolume, ok := takeLock(w, r, vmLocks, volumeLock(projectID, v.ID))
		if !ok {
			return
		}
		defer unlockVolume()
		// Read it again under the lock: a change that held the lock may have detached or moved it.
		lockedVM := v.VMID
		if v, err = store.GetVolume(r.Context(), projectID, v.ID); err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if v.VMID == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if v.VMID != lockedVM {
			writeError(w, http.StatusConflict, "VOLUME_BUSY", "the volume changed while the request waited; try again")
			return
		}
		// A VM being deleted may still run on it; the volume comes free with the VM's record.
		if vm, err := store.GetVirtualMachine(r.Context(), projectID, v.VMID); err == nil {
			auditDetail(w, "vm:"+detailName(vm.Name))
			if !refuseWhileVMDeleting(w, vm) || !refuseWhileVMBackedUp(w, r, store, vm) {
				return
			}
		}
		if !moves.refuse(w, r, v.VMID) {
			return
		}
		if err := provisioner.DetachVolume(r.Context(), v.VMID, v.ID); err != nil {
			log.Printf("detach volume %s from %s: %v", v.ID, v.VMID, err)
			writeError(w, http.StatusBadGateway, "VOLUME_DETACH_FAILED", "failed to detach the volume in the cluster")
			return
		}
		if err := store.DetachVolume(r.Context(), projectID, v.ID); err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// deletable says whether a detached volume in this state can be deleted: not while a VM still holds it. One being
// created can be, because the cluster may never finish it.
func deletable(status string) bool {
	return status == kubevirt.VolumeAvailable || status == kubevirt.VolumeCreating || status == kubevirt.VolumeFailed || status == kubevirt.VolumeMissing ||
		status == volumeHeld
}

// isStoreVolumeError says whether err is one of the store's own refusals rather than a cluster failure
// passed back from the delete callback.
func isStoreVolumeError(err error) bool {
	for _, known := range []error{storepkg.ErrVolumeNotFound, storepkg.ErrVolumeAttached, storepkg.ErrVolumeReverting,
		storepkg.ErrBackupInProgress, storepkg.ErrVolumeRestoring} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

// attachRefusal says why the store refused an attach, in words fit for the person: its own words for what it knows,
// a plain one for the rest.
func attachRefusal(err error) (reason, why string) {
	switch {
	case errors.Is(err, storepkg.ErrBackupInProgress):
		return "BACKUP_IN_PROGRESS", err.Error()
	case errors.Is(err, storepkg.ErrVMRestoring):
		return "VM_RESTORING", err.Error()
	case errors.Is(err, storepkg.ErrVolumeLimitReached):
		return "VOLUME_LIMIT_REACHED", err.Error()
	case errors.Is(err, storepkg.ErrNotFound):
		return "VM_NOT_FOUND", "the virtual machine is being deleted or is gone"
	}
	return "", "it could not be recorded; attach it from the volume"
}

// notAttached answers that volume v was created but not attached, saying why, with reason the code the refusal has on
// its own when it is known: the console shows what that code says.
func notAttached(w http.ResponseWriter, v domain.Volume, reason, why string) {
	notAttachedAs(w, http.StatusConflict, v, reason, why)
}

// notAttachedAs is notAttached with its own status: a failure of the cluster is not a conflict.
func notAttachedAs(w http.ResponseWriter, status int, v domain.Volume, reason, why string) {
	failure := map[string]string{"code": "VOLUME_CREATED_NOT_ATTACHED", "message": "volume " + v.Name + " was created but not attached: " + why}
	if reason != "" {
		failure["reason"] = reason
	}
	writeJSON(w, status, map[string]any{"error": failure})
}

// refusedWith runs a check that answers the request itself when it refuses, keeps that answer instead, and returns its
// code and message.
func refusedWith(check func(http.ResponseWriter) bool) (code, message string, refused bool) {
	var kept keptAnswer
	if check(&kept) {
		return "", "", false
	}
	var answer struct {
		Error struct{ Code, Message string }
	}
	_ = json.Unmarshal(kept.body.Bytes(), &answer)
	return answer.Error.Code, answer.Error.Message, true
}

// keptAnswer is a response kept rather than sent.
type keptAnswer struct {
	header http.Header
	body   bytes.Buffer
}

func (k *keptAnswer) Header() http.Header {
	if k.header == nil {
		k.header = http.Header{}
	}
	return k.header
}
func (k *keptAnswer) Write(b []byte) (int, error) { return k.body.Write(b) }
func (k *keptAnswer) WriteHeader(int)             {}
