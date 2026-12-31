package httpapi

import (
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

// volumeRestoring is the status of a volume still being filled from its backup.
const volumeRestoring = "Restoring"

// volumeHeld is the status of a volume that may hold data it was not made from: see domain.RestoreHeld.
const volumeHeld = "Held"

// BackupStore is what the backup routes keep in the database.
type BackupStore interface {
	ListBackups(ctx context.Context, projectID string) ([]domain.Backup, error)
	GetBackup(ctx context.Context, projectID string, id string) (domain.Backup, error)
	CreateBackup(ctx context.Context, projectID string, name string, v domain.Volume, createdBy string) (domain.Backup, error)
	CreateVMBackup(ctx context.Context, projectID string, name string, vmID string, createdBy string) (domain.Backup, error)
	MarkBackupDeleting(ctx context.Context, projectID string, id string) error
	ForgetBackup(ctx context.Context, projectID string, id string) (domain.Backup, error)
	CreateVolumeFromBackup(ctx context.Context, projectID string, name string, b domain.Backup) (domain.Volume, error)
	ListVolumesFromBackup(ctx context.Context, projectID string, backupID string) ([]domain.Volume, error)
	CancelRestore(ctx context.Context, projectID string, volumeID string) (domain.Volume, error)
	AcceptRestore(ctx context.Context, projectID string, volumeID string) (domain.Volume, error)
	FailQueuedRestore(ctx context.Context, volumeID string, why string) error
	GetBackupStore(ctx context.Context) (domain.BackupStoreState, error)
	ListAllBackups(ctx context.Context) ([]domain.Backup, error)
	UnfinishedRestores(ctx context.Context) ([]int64, error)
	CreateVMFromBackup(ctx context.Context, projectID string, input domain.RestoreVMInput, b domain.Backup) (domain.VirtualMachineProvisioningPlan, error)
	CancelVMRestore(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error)
	AcceptVMRestore(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error)
	FailQueuedVMRestore(ctx context.Context, vmID string, why string) error
}

// Backups are volume backups, when the API has a backup store.
type Backups struct {
	Store BackupStore
	Line  *BackupLine
	// ReadMiBps is the movers' read limit, for estimates; 0 means no limit, and then no estimate.
	ReadMiBps int64
}

// moverStartStop is about how long a mover pod takes to be scheduled, start and be removed.
const moverStartStop = 60

// copySeconds is about how long the line takes over one copy of so many bytes, at the read limit.
func copySeconds(bytes int64, readMiBps int64) int64 {
	rate := readMiBps << 20
	return (bytes+rate-1)/rate + moverStartStop
}

// estimate is about how long a backup of so many bytes, asked for now, holds its volume: the restores and backups
// ahead of it in the line, then its own copy. It is 0 when the movers have no read limit to go by.
func (b *Backups) estimate(ctx context.Context, bytes int64) (int64, error) {
	if b.ReadMiBps <= 0 {
		return 0, nil
	}
	restores, err := b.Store.UnfinishedRestores(ctx)
	if err != nil {
		return 0, err
	}
	all, err := b.Store.ListAllBackups(ctx)
	if err != nil {
		return 0, err
	}
	var ahead int64
	// A restore reads its disk three times: to see it is blank, to fill it, and to check it.
	for _, size := range restores {
		ahead += copySeconds(3*size, b.ReadMiBps)
	}
	for _, waiting := range all {
		if waiting.Status == domain.BackupQueued || waiting.Status == domain.BackupRunning {
			ahead += copySeconds(max(waiting.SizeBytes-waiting.ProgressBytes, 0), b.ReadMiBps)
		}
	}
	// What is ahead in the line is given in steps of estimateStep, up; its own copy as it is.
	ahead = (ahead + estimateStep - 1) / estimateStep * estimateStep
	return ahead + copySeconds(bytes, b.ReadMiBps), nil
}

// estimateStep is the step an estimate is given in, in seconds.
const estimateStep = 5 * 60

// backupRecord is the admin route that deletes a backup's record only.
const backupRecord = "/api/v1/admin/backup-records/{projectID}/{backupID}"

// storeLostAfter is how long after a check last read the store it can count as lost, for its records alone to go.
const storeLostAfter = 24 * time.Hour

// storeLost says whether the store counts as lost: no check has read it for storeLostAfter, and something says it is
// gone, the last check failing or the line hanging on it. Either alone says little: a mover pod that did not start, or
// a server down for an hour, is not a store lost; nor is a store not read for a day only because the API was off, an
// old database was put back, or one long copy held the checks off. A store found to be another one is lost at once.
func storeLost(st domain.BackupStoreState, hung bool) bool {
	if st.CheckError == storepkg.StoreNotThisOne || st.ReadAt == nil {
		return true
	}
	return st.ReadAge >= storeLostAfter && (st.CheckError != "" || hung)
}

// backupStoreView is what the console is told of the store. Known is false until a check has found the mark this
// database keeps, and whenever the last one did not.
type backupStoreView struct {
	Known      bool       `json:"known"`
	Storage    string     `json:"storage"`
	Stuck      bool       `json:"stuck"`
	StuckSince *time.Time `json:"stuckSince,omitempty"`
	CheckedAt  *time.Time `json:"checkedAt,omitempty"`
	// The rest is for admins only: the last check's error, the store's space, the movers' read limit, and how many
	// copies wait or run.
	CheckError string `json:"checkError,omitempty"`
	FreeBytes  int64  `json:"freeBytes,omitempty"`
	TotalBytes int64  `json:"totalBytes,omitempty"`
	ReadMiBps  int64  `json:"readMiBps,omitempty"`
	Waiting    *int   `json:"waiting,omitempty"`
}

func (b *Backups) view(ctx context.Context, admin bool) (backupStoreView, error) {
	st, err := b.Store.GetBackupStore(ctx)
	if err != nil {
		return backupStoreView{}, err
	}
	line := b.Line.Status()
	v := backupStoreView{Known: st.StoreID != "" && st.CheckedAt != nil && st.CheckError == "", Storage: line.Storage, Stuck: line.Stuck,
		StuckSince: line.StuckSince, CheckedAt: st.CheckedAt}
	if admin {
		v.CheckError, v.FreeBytes, v.TotalBytes, v.ReadMiBps = st.CheckError, st.FreeBytes, st.TotalBytes, b.ReadMiBps
		restores, err := b.Store.UnfinishedRestores(ctx)
		if err != nil {
			return backupStoreView{}, err
		}
		all, err := b.Store.ListAllBackups(ctx)
		if err != nil {
			return backupStoreView{}, err
		}
		waiting := len(restores)
		for _, backup := range all {
			if backup.Status == domain.BackupQueued || backup.Status == domain.BackupRunning {
				waiting++
			}
		}
		v.Waiting = &waiting
	}
	return v, nil
}

func writeBackupError(w http.ResponseWriter, err error) {
	switch {
	case writeQuotaError(w, err):
	case errors.Is(err, storepkg.ErrBackupNameInvalid):
		writeError(w, http.StatusBadRequest, "INVALID_BACKUP_NAME", err.Error())
	case errors.Is(err, storepkg.ErrBackupNameTaken):
		writeError(w, http.StatusConflict, "BACKUP_NAME_TAKEN", err.Error())
	case errors.Is(err, storepkg.ErrBackupNotFound):
		writeError(w, http.StatusNotFound, "BACKUP_NOT_FOUND", "backup was not found")
	case errors.Is(err, storepkg.ErrBackupNotReady):
		writeError(w, http.StatusConflict, "BACKUP_NOT_READY", "the backup is not ready yet")
	case errors.Is(err, storepkg.ErrBackupNotVolume):
		writeError(w, http.StatusBadRequest, "BACKUP_NOT_VOLUME", err.Error())
	case errors.Is(err, storepkg.ErrBackupInUse):
		writeError(w, http.StatusConflict, "BACKUP_IN_USE", strings.TrimPrefix(err.Error(), storepkg.ErrBackupInUse.Error()+": "))
	case errors.Is(err, storepkg.ErrVolumeAttached):
		writeError(w, http.StatusConflict, "VOLUME_ATTACHED", "detach the volume before backing it up")
	default:
		writeVolumeError(w, 0, err)
	}
}

// createVMBackup asks for a backup of a stopped VM, its root disk and its attached volumes, under the VM's lock: no
// start, attach or snapshot of it can come between the look and the record, and from the record on they are refused.
func createVMBackup(w http.ResponseWriter, r *http.Request, backups *Backups, store Store, snapshots SnapshotStateReader, disks diskReaders, locks *vpcLocks, projectID, name, vmID, createdBy string) {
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
	auditDetail(w, "vm:"+detailName(vm.Name))
	if !refuseWhileVMDeleting(w, vm) || !refuseWhileVMReverting(w, vm) || !refuseUnlessHalted(w, r, snapshots, vm) ||
		!refuseWhileRootSnapshotting(w, r, store, snapshots, vm) {
		return
	}
	attached, err := store.ListVolumesOfVM(r.Context(), projectID, vm.ID)
	if err != nil {
		writeBackupError(w, err)
		return
	}
	volumeIDs := make([]string, len(attached))
	for i, v := range attached {
		volumeIDs[i] = v.ID
	}
	if !refuseWhileSnapshotting(w, r, store, snapshots, projectID, volumeIDs) {
		return
	}
	// A disk that still grows would be copied at a size other than the one the backup records. The VM's lock keeps a
	// grow from starting until the backup is recorded, and from then on the store refuses one.
	read, cancel := context.WithTimeout(r.Context(), stateToChangeTimeout)
	growing, err := vmDisksGrowing(read, store, disks.status, disks.volumes, disks.growth, vm, false)
	cancel()
	if err != nil {
		log.Printf("backup of %s: read its disks: %v", vm.ID, err)
		writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not read whether the virtual machine's disks are growing; try again")
		return
	}
	if growing {
		writeError(w, http.StatusConflict, "VM_DISK_GROWING", "a disk of the virtual machine is still growing; try again once that is done")
		return
	}
	b, err := backups.Store.CreateVMBackup(r.Context(), projectID, name, vm.ID, createdBy)
	if err != nil {
		writeBackupError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": b})
}

// registerBackupRoutes serves volume backups. Without a backup store every route answers that there are none.
// diskReaders tell whether disks still grow to their size.
type diskReaders struct {
	status  StatusReader
	volumes VolumeStateReader
	growth  VolumeGrowthReader
}

func registerBackupRoutes(router chi.Router, backups *Backups, store Store, provisioner Provisioner, volumes VolumeStateReader, snapshots SnapshotStateReader, disks diskReaders, locks *vpcLocks) {
	const base = "/api/v1/projects/{projectID}/backups"
	if backups == nil {
		off := func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "BACKUPS_UNAVAILABLE", "this cloud has no backup store")
		}
		router.Get(base, off)
		router.Post(base, off)
		router.Get(base+"/{backupID}", off)
		router.Delete(base+"/{backupID}", off)
		router.Post(base+"/{backupID}/volumes", off)
		router.Post("/api/v1/projects/{projectID}/volumes/{volumeID}/restore/cancel", off)
		router.Post("/api/v1/projects/{projectID}/volumes/{volumeID}/restore/accept", off)
		router.Get("/api/v1/projects/{projectID}/volumes/{volumeID}/backup-estimate", off)
		router.Get("/api/v1/projects/{projectID}/vms/{vmID}/backup-estimate", off)
		router.Get("/api/v1/admin/backup-store", off)
		router.Delete(backupRecord, off)
		return
	}

	router.Get(base, func(w http.ResponseWriter, r *http.Request) {
		list, err := backups.Store.ListBackups(r.Context(), chi.URLParam(r, "projectID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		view, err := backups.view(r.Context(), false)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list, "store": view})
	})

	router.Get(base+"/{backupID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		b, err := backups.Store.GetBackup(r.Context(), projectID, chi.URLParam(r, "backupID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		made, err := backups.Store.ListVolumesFromBackup(r.Context(), projectID, b.ID)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": b, "volumes": withVolumeState(r.Context(), volumes, made)})
	})

	router.Post(base, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Name     string `json:"name"`
			VolumeID string `json:"volumeId"`
			VMID     string `json:"vmId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		if (request.VolumeID == "") == (request.VMID == "") {
			writeError(w, http.StatusBadRequest, "INVALID_BACKUP_SOURCE", "give either a volume or a virtual machine to back up")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		if view, err := backups.view(r.Context(), false); err != nil || !view.Known {
			writeError(w, http.StatusServiceUnavailable, "BACKUP_STORE_UNKNOWN", "the backup store has not been checked yet, or the last check failed")
			return
		}
		createdBy := ""
		if u, ok := CurrentUser(r.Context()); ok {
			createdBy = u.ID
		}
		if request.VMID != "" {
			createVMBackup(w, r, backups, store, snapshots, disks, locks, projectID, request.Name, request.VMID, createdBy)
			return
		}
		unlockVolume, ok := takeLock(w, r, locks, volumeLock(projectID, request.VolumeID))
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := store.GetVolume(r.Context(), projectID, request.VolumeID)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		auditDetail(w, "volumes:"+detailName(v.Name))
		if !refuseWhileSnapshotting(w, r, store, snapshots, projectID, []string{v.ID}) {
			return
		}
		state, ok := volumeStateToChange(r.Context(), w, volumes, v)
		if !ok {
			return
		}
		// Only a volume no VM writes to, and that is not being made or changed.
		if v.VMID == "" && state.Status != kubevirt.VolumeAvailable {
			writeError(w, http.StatusConflict, "VOLUME_BUSY", "a backup can be taken only of an available volume; it is "+state.Status)
			return
		}
		// As for a VM: not while its disk still grows, nor while that is not known, where disks grow at all. A grow
		// the cluster stopped with an error does not hold it up: the backup records the size asked for. The volume's
		// lock keeps a grow from starting until the backup is recorded.
		if (state.Growing && state.GrowMessage == "" || state.GrowthUnread) && disks.growth != nil {
			grows, err := disks.growth.VolumeGrowthSupported(r.Context())
			if err != nil {
				log.Printf("backup of %s: read whether disks grow: %v", v.ID, err)
				writeError(w, http.StatusServiceUnavailable, "VOLUME_STATE_UNAVAILABLE", "could not read whether the volume is growing; try again")
				return
			}
			if grows && state.GrowthUnread {
				writeError(w, http.StatusServiceUnavailable, "VOLUME_STATE_UNAVAILABLE", "could not read whether the volume is growing; try again")
				return
			}
			if grows {
				writeError(w, http.StatusConflict, "VOLUME_GROWING", "the volume is still growing to its last size; try again once that is done")
				return
			}
		}
		b, err := backups.Store.CreateBackup(r.Context(), projectID, request.Name, v, createdBy)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": b})
	})

	// Delete cancels a backup that waits or is being copied, and asks for a ready or failed one's files to go.
	router.Delete(base+"/{backupID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		b, err := backups.Store.GetBackup(r.Context(), projectID, chi.URLParam(r, "backupID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		if b.Status == domain.BackupReady || b.Status == domain.BackupFailed {
			// Its files, or what a failed copy left, are deleted by name of IDs; with a store that cannot be read, or is another one, that could not be
			// told to have happened.
			if view, err := backups.view(r.Context(), false); err != nil || !view.Known {
				writeError(w, http.StatusConflict, "BACKUP_STORE_UNKNOWN", "the backup store cannot be read now; delete the backup once it can")
				return
			}
		}
		if err := backups.Store.MarkBackupDeleting(r.Context(), projectID, b.ID); err != nil {
			writeBackupError(w, err)
			return
		}
		if b.Status == domain.BackupQueued {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	router.Post(base+"/{backupID}/volumes", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		b, err := backups.Store.GetBackup(r.Context(), projectID, chi.URLParam(r, "backupID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		unlock, ok := takeLock(w, r, locks, newVolumeLock(projectID, request.Name))
		if !ok {
			return
		}
		defer unlock()
		v, err := backups.Store.CreateVolumeFromBackup(r.Context(), projectID, request.Name, b)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		// A blank disk of the backup's size, which the line fills in its turn.
		if err := provisioner.CreateVolume(r.Context(), v); err != nil {
			log.Printf("provision volume %s from backup %s: %v", v.ID, b.ID, err)
			if ferr := backups.Store.FailQueuedRestore(r.Context(), v.ID, "the blank disk could not be made"); ferr != nil {
				log.Printf("fail restore of %s: %v", v.ID, ferr)
			}
			removeFailedVolume(r.Context(), store, provisioner, v)
			writeVolumeError(w, http.StatusBadGateway, errVolumeProvision)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": applyVolumeStates([]domain.Volume{v}, nil)[0]})
	})

	// Cancel stops the filling of a volume from its backup. One still waiting goes at once; one being filled goes
	// once the line has stopped its pod.
	router.Post("/api/v1/projects/{projectID}/volumes/{volumeID}/restore/cancel", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		unlockVolume, ok := takeLock(w, r, locks, volumeLock(chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")))
		if !ok {
			return
		}
		defer unlockVolume()
		// A waiting restore's volume is deleted at once, its disk with it: not while the disk is in use, as it may then
		// hold data.
		if v, err := store.GetVolume(r.Context(), projectID, chi.URLParam(r, "volumeID")); err == nil && v.RestoreState == domain.RestoreQueued {
			states, err := volumes.VolumeStates(r.Context(), []domain.Volume{v})
			if err != nil {
				log.Printf("read the state of volume %s: %v", v.ID, err)
				writeError(w, http.StatusServiceUnavailable, "VOLUME_STATE_UNAVAILABLE", "the volume's state could not be read from the cluster; try again")
				return
			}
			if st, ok := states[v.ID]; ok && !deletable(st.Status) {
				writeError(w, http.StatusConflict, "VOLUME_BUSY", "the volume's disk is "+st.Status+"; it may hold data, so it is not deleted")
				return
			}
		}
		v, err := backups.Store.CancelRestore(r.Context(), projectID, chi.URLParam(r, "volumeID"))
		if errors.Is(err, storepkg.ErrRestoreNotRunning) {
			writeError(w, http.StatusConflict, "RESTORE_NOT_RUNNING", "the volume is not being made from its backup now")
			return
		}
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if v.RestoreState != domain.RestoreQueued {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if err := backups.Store.FailQueuedRestore(r.Context(), v.ID, storepkg.RestoreCancelled); err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		err = store.DeleteVolume(r.Context(), projectID, v.ID, func(v domain.Volume) error { return provisioner.DeleteVolume(r.Context(), v) })
		if err != nil {
			log.Printf("delete cancelled volume %s: %v", v.ID, err)
			writeError(w, http.StatusBadGateway, "VOLUME_DELETE_FAILED", "the restore was cancelled, but the volume could not be deleted; delete it")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// Accept keeps a held volume as it is, for its owner who has looked at what is on it.
	router.Post("/api/v1/projects/{projectID}/volumes/{volumeID}/restore/accept", func(w http.ResponseWriter, r *http.Request) {
		unlockVolume, ok := takeLock(w, r, locks, volumeLock(chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")))
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := backups.Store.AcceptRestore(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID"))
		if errors.Is(err, storepkg.ErrVolumeRestoring) {
			writeError(w, http.StatusConflict, "RESTORE_NOT_HELD", "only a volume held after its restore can be kept as it is")
			return
		}
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": applyVolumeStates([]domain.Volume{v}, nil)[0]})
	})

	// The estimate is about how long a backup of the VM, its root disk and attached volumes, asked for now, would hold it.
	router.Get("/api/v1/projects/{projectID}/vms/{vmID}/backup-estimate", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		vm, err := store.GetVirtualMachine(r.Context(), projectID, chi.URLParam(r, "vmID"))
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		volumes, err := store.ListVolumesOfVM(r.Context(), projectID, vm.ID)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		size := vm.RootDiskBytes
		for _, v := range volumes {
			size += v.SizeBytes
		}
		seconds, err := backups.estimate(r.Context(), size)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]int64{"seconds": seconds}})
	})

	// The estimate is about how long a backup of the volume, asked for now, would hold it.
	router.Get("/api/v1/projects/{projectID}/volumes/{volumeID}/backup-estimate", func(w http.ResponseWriter, r *http.Request) {
		v, err := store.GetVolume(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID"))
		if err != nil {
			writeBackupError(w, err)
			return
		}
		seconds, err := backups.estimate(r.Context(), v.SizeBytes)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]int64{"seconds": seconds}})
	})

	// For a store lost for good: the record of a backup goes, its files stay wherever the store is. Only while the
	// store cannot be read; one that can be has its files deleted the usual way.
	router.Delete(backupRecord, func(w http.ResponseWriter, r *http.Request) {
		projectID, id := chi.URLParam(r, "projectID"), chi.URLParam(r, "backupID")
		b, err := backups.Store.GetBackup(r.Context(), projectID, id)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		// Named now: once the record is gone nothing else tells which backup it was.
		auditName(w, b.Name)
		auditDetail(w, "record-only", "files-left-on-store")
		st, err := backups.Store.GetBackupStore(r.Context())
		if err != nil {
			writeBackupError(w, err)
			return
		}
		if !storeLost(st, backups.Line.Status().Stuck) {
			writeError(w, http.StatusConflict, "BACKUP_STORE_READABLE", fmt.Sprintf("the backup store was read at %s; a backup's record alone "+
				"can be deleted once no check has read it for 24 hours, from %s, and the last check failed or the backup line is stuck. "+
				"Until then delete the backup from its project so its files go too",
				st.ReadAt.UTC().Format(time.RFC3339), st.ReadAt.Add(storeLostAfter).UTC().Format(time.RFC3339)))
			return
		}
		gone, err := backups.Store.ForgetBackup(r.Context(), projectID, id)
		switch {
		case errors.Is(err, storepkg.ErrBackupBeingCopied):
			writeError(w, http.StatusConflict, "BACKUP_BEING_COPIED", err.Error())
		case errors.Is(err, storepkg.ErrBackupLineBusy):
			writeError(w, http.StatusConflict, "BACKUP_LINE_BUSY", strings.TrimPrefix(err.Error(), storepkg.ErrBackupLineBusy.Error()+": "))
		case err != nil:
			writeBackupError(w, err)
		default:
			log.Printf("backup %s/%s (%s): record deleted; its files were not deleted from the store", gone.ProjectID, gone.ID, gone.Name)
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": gone.ID, "projectId": gone.ProjectID, "name": gone.Name,
				"filesDeleted": false, "message": "the record was deleted; the backup's files were not deleted from the store"}})
		}
	})

	router.Get("/api/v1/admin/backup-store", func(w http.ResponseWriter, r *http.Request) {
		view, err := backups.view(r.Context(), true)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": view})
	})
}
