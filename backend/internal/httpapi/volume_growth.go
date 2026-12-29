package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VolumeGrowthReader says whether volumes' disks can grow: the storage class they are made on lets them; and how
// large a disk is, as its claim asks, false when that is not known.
type VolumeGrowthReader interface {
	VolumeGrowthSupported(ctx context.Context) (bool, error)
	VolumeDiskBytes(ctx context.Context, v domain.Volume) (int64, bool)
	RootDiskBytes(ctx context.Context, vm domain.VirtualMachine) (int64, bool)
}

// rowStore reads the rows of disks again.
type rowStore interface {
	GetVolume(context.Context, string, string) (domain.Volume, error)
	GetVirtualMachine(context.Context, string, string) (domain.VirtualMachine, error)
}

// currentVolume and currentVM read a row again, as the store has it now. A row that is not there is
// kubevirt.ErrRowGone: its disk is left. Any other failure stays an error.
func currentVolume(store rowStore) func(context.Context, domain.Volume) (domain.Volume, error) {
	return func(ctx context.Context, v domain.Volume) (domain.Volume, error) {
		now, err := store.GetVolume(ctx, v.ProjectID, v.ID)
		return now, rowGone(err)
	}
}

func currentVM(store rowStore) func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
	return func(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachine, error) {
		now, err := store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
		return now, rowGone(err)
	}
}

// moveReader says whether a VM is being moved to another host.
type moveReader interface {
	VMMoving(ctx context.Context, vmID string) (moving, restarts bool, err error)
}

// volumeToGrow and vmToGrow are currentVolume and currentVM for the loop, which holds no lock: the disks of a VM that is
// being moved stay as they are until it is there. The requests refuse that themselves.
func volumeToGrow(store diskGrowStore) func(context.Context, domain.Volume) (domain.Volume, error) {
	return func(ctx context.Context, v domain.Volume) (domain.Volume, error) {
		now, err := currentVolume(store)(ctx, v)
		if err != nil || now.VMID == "" {
			return now, err
		}
		return now, staysWhileMoving(ctx, store, now.VMID)
	}
}

func vmToGrow(store diskGrowStore) func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
	return func(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachine, error) {
		now, err := currentVM(store)(ctx, vm)
		if err != nil {
			return now, err
		}
		return now, staysWhileMoving(ctx, store, now.ID)
	}
}

func staysWhileMoving(ctx context.Context, moves moveReader, vmID string) error {
	moving, _, err := moves.VMMoving(ctx, vmID)
	switch {
	case err != nil:
		return fmt.Errorf("read whether %s is being moved: %w", vmID, err)
	case moving:
		return fmt.Errorf("%w: %s is being moved", kubevirt.ErrDiskStays, vmID)
	}
	return nil
}

func rowGone(err error) error {
	if errors.Is(err, storepkg.ErrNotFound) || errors.Is(err, storepkg.ErrVolumeNotFound) {
		return fmt.Errorf("%w: %w", kubevirt.ErrRowGone, err)
	}
	return err
}

// readVolumeGrowth says for /health whether disks can grow: it waits no longer than for any other state of the cluster.
func readVolumeGrowth(ctx context.Context, reader VolumeGrowthReader) (bool, error) {
	if reader == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	return reader.VolumeGrowthSupported(ctx)
}

// volumeGrowth says whether disks can grow, and whether that could be told: known is false when the cluster could
// not be read.
func volumeGrowth(ctx context.Context, reader VolumeGrowthReader) (ok, known bool) {
	if reader == nil {
		return false, true
	}
	ok, err := reader.VolumeGrowthSupported(ctx)
	if err != nil {
		log.Printf("check volume growth: %v", err)
		return false, false
	}
	return ok, true
}

// refuseUnlessDisksGrow answers a grow where disks cannot grow, or where that cannot be told now, and says whether it
// did.
func refuseUnlessDisksGrow(w http.ResponseWriter, r *http.Request, reader VolumeGrowthReader) bool {
	switch ok, known := volumeGrowth(r.Context(), reader); {
	case !known:
		writeError(w, http.StatusServiceUnavailable, "VOLUME_GROWTH_UNKNOWN", "could not read whether the storage class lets disks grow; try again")
		return true
	case !ok:
		writeError(w, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE", "the storage class of this cluster does not let disks grow")
		return true
	}
	return false
}

// registerVolumeGrowthRoute serves POST .../volumes/{id}/grow {"sizeGiB": n}. A volume grows while it is available
// or in use, never to a smaller size. The database takes the size within the project's limits first; then the
// cluster is asked for it. When the cluster does not answer, the volume stays grown in the database, growing, and
// DiskGrowSync asks again.
func registerVolumeGrowthRoute(router chi.Router, store Store, provisioner Provisioner, reader VolumeStateReader, growth VolumeGrowthReader, moves *VMMoves, locks *vpcLocks) {
	router.Post("/api/v1/projects/{projectID}/volumes/{volumeID}/grow", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			SizeGiB int `json:"sizeGiB"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_VOLUME_REQUEST", "the request body is not valid JSON")
			return
		}
		if request.SizeGiB > domain.VolumeMaxGiB {
			writeVolumeError(w, 0, storepkg.ErrVolumeSizeOutOfRange)
			return
		}
		if refuseUnlessDisksGrow(w, r, growth) {
			return
		}
		projectID, volumeID := chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")
		v, err := store.GetVolume(r.Context(), projectID, volumeID)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		// The VM's lock comes before the volume's, as for attaching.
		vmID := v.VMID
		if vmID != "" {
			unlockVM, ok := lockVM(w, r, locks, projectID, vmID)
			if !ok {
				return
			}
			defer unlockVM()
		}
		unlock, ok := takeLock(w, r, locks, volumeLock(projectID, volumeID))
		if !ok {
			return
		}
		defer unlock()
		if v, err = store.GetVolume(r.Context(), projectID, volumeID); err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		auditDetail(w, fmt.Sprintf("sizeGiB:%d", request.SizeGiB))
		if v.VMID != vmID {
			writeError(w, http.StatusConflict, "VOLUME_BUSY", "the volume changed while the request waited; try again")
			return
		}
		if vmID != "" {
			if vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID); err == nil && !refuseWhileVMDeleting(w, vm) {
				return
			}
			if !moves.refuse(w, r, vmID) {
				return
			}
		}
		if v, ok = volumeStateToChange(r.Context(), w, reader, v); !ok {
			return
		}
		switch {
		case v.Growing:
			writeError(w, http.StatusConflict, "VOLUME_GROWING", "the volume is still growing to its last size")
			return
		case v.Status != kubevirt.VolumeAvailable && v.Status != kubevirt.VolumeInUse:
			writeError(w, http.StatusConflict, "VOLUME_NOT_GROWABLE", "a volume can grow only when it is available or in use; it is "+v.Status)
			return
		}
		// A disk at least this large already, as after a restore of an older database, would not grow: say how large
		// it is instead of taking the size for done.
		if disk, known := growth.VolumeDiskBytes(r.Context(), v); known && disk >= int64(request.SizeGiB)<<30 {
			writeDiskLarger(w, "VOLUME_DISK_LARGER", disk,
				fmt.Sprintf("the volume's disk is %d MiB already, as large as asked or larger; the database says %d MiB", disk>>20, v.SizeBytes>>20))
			return
		}
		grown, err := store.GrowVolume(r.Context(), projectID, volumeID, int64(request.SizeGiB)<<30)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if err := provisioner.GrowVolumeDisks(r.Context(), []domain.Volume{grown}, currentVolume(store)); err != nil {
			log.Printf("grow volume %s: %v; asked again later", grown.ID, err)
		}
		grown.Status, grown.Growing = v.Status, true
		writeJSON(w, http.StatusAccepted, map[string]any{"data": grown})
	})
}

// registerRootDiskGrowthRoute serves POST .../vms/{id}/grow-root-disk {"sizeGiB": n}, as for volumes: a VM's root
// disk grows, running or stopped, once it is made, never while it is reverted or the VM deleted or moved.
func registerRootDiskGrowthRoute(router chi.Router, store Store, provisioner Provisioner, status StatusReader, growth VolumeGrowthReader, moves *VMMoves, locks *vpcLocks) {
	router.Post("/api/v1/projects/{projectID}/vms/{vmID}/grow-root-disk", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			SizeGiB int `json:"sizeGiB"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_VM_REQUEST", "the request body is not valid JSON")
			return
		}
		if request.SizeGiB > domain.VolumeMaxGiB {
			writeError(w, http.StatusBadRequest, "ROOT_DISK_TOO_LARGE", storepkg.ErrRootDiskTooLarge.Error())
			return
		}
		if refuseUnlessDisksGrow(w, r, growth) {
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
		auditDetail(w, fmt.Sprintf("sizeGiB:%d", request.SizeGiB))
		if !refuseWhileVMDeleting(w, vm) || !refuseWhileVMReverting(w, vm) || !moves.refuse(w, r, vm.ID) {
			return
		}
		read, cancel := context.WithTimeout(r.Context(), stateToChangeTimeout)
		defer cancel()
		detail, err := status.GetVirtualMachineDetail(read, vm)
		if err != nil || detail.StateUnread {
			log.Printf("read root disk of %s: %v", vm.ID, err)
			writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not read the virtual machine's root disk; try again")
			return
		}
		switch {
		case detail.DataVolumePhase != "Succeeded":
			writeError(w, http.StatusConflict, "VM_DISK_NOT_READY", "the virtual machine's root disk is not made yet")
			return
		case detail.RootDiskGrowing:
			writeError(w, http.StatusConflict, "ROOT_DISK_GROWING", "the root disk is still growing to its last size")
			return
		}
		if disk, known := growth.RootDiskBytes(r.Context(), vm); known && disk >= int64(request.SizeGiB)<<30 {
			writeDiskLarger(w, "ROOT_DISK_LARGER", disk,
				fmt.Sprintf("the root disk is %d MiB already, as large as asked or larger; the database says %d MiB", disk>>20, vm.RootDiskBytes>>20))
			return
		}
		grown, err := store.GrowRootDisk(r.Context(), projectID, vmID, int64(request.SizeGiB)<<30)
		switch {
		case writeQuotaError(w, err):
			return
		case errors.Is(err, storepkg.ErrVolumeNotLarger):
			writeError(w, http.StatusBadRequest, "ROOT_DISK_NOT_LARGER", "the new size must be larger than the root disk")
			return
		case errors.Is(err, storepkg.ErrRootDiskTooLarge):
			writeError(w, http.StatusBadRequest, "ROOT_DISK_TOO_LARGE", err.Error())
			return
		case errors.Is(err, storepkg.ErrVMReverting):
			writeError(w, http.StatusConflict, "VM_REVERTING", err.Error())
			return
		case errors.Is(err, storepkg.ErrVMDeleting):
			writeError(w, http.StatusConflict, "VM_DELETING", err.Error())
			return
		case errors.Is(err, storepkg.ErrBackupInProgress):
			writeError(w, http.StatusConflict, "BACKUP_IN_PROGRESS", err.Error())
			return
		case errors.Is(err, storepkg.ErrVMRestoring):
			writeError(w, http.StatusConflict, "VM_RESTORING", err.Error())
			return
		case errors.Is(err, storepkg.ErrNotFound):
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		case err != nil:
			log.Printf("grow root disk of %s: %v", vmID, err)
			writeError(w, http.StatusInternalServerError, "VM_REQUEST_FAILED", "failed to grow the root disk")
			return
		}
		if err := provisioner.GrowRootDisks(r.Context(), []domain.VirtualMachine{grown}, currentVM(store)); err != nil {
			log.Printf("grow root disk of %s: %v; asked again later", grown.ID, err)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"data": grown})
	})
}

// DiskGrowSync asks the cluster again for the size of every volume and root disk whose claim asks for less: a grow
// whose request failed, or never went out because the API stopped between the database and the cluster.
type DiskGrowSync struct {
	store       diskGrowStore
	provisioner diskGrowProvisioner
	growth      VolumeGrowthReader
	failures    failureLog
}

type diskGrowStore interface {
	ListAllVolumes(context.Context) ([]domain.Volume, error)
	ListAllVirtualMachines(context.Context) ([]domain.VirtualMachine, error)
	GetVolume(context.Context, string, string) (domain.Volume, error)
	GetVirtualMachine(context.Context, string, string) (domain.VirtualMachine, error)
	moveReader
}

type diskGrowProvisioner interface {
	GrowVolumeDisks(context.Context, []domain.Volume, func(context.Context, domain.Volume) (domain.Volume, error)) error
	GrowRootDisks(context.Context, []domain.VirtualMachine, func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error
}

func NewDiskGrowSync(store diskGrowStore, provisioner diskGrowProvisioner, growth VolumeGrowthReader) *DiskGrowSync {
	return &DiskGrowSync{store: store, provisioner: provisioner, growth: growth, failures: failureLog{"disk grow sync", map[string]time.Time{}}}
}

func (s *DiskGrowSync) Run(ctx context.Context, every time.Duration) {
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

// diskGrowRound is how long one round of the disk grow loop may take.
var diskGrowRound = changeTimeout

func (s *DiskGrowSync) round(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, diskGrowRound)
	defer cancel()
	failures := map[string]error{}
	// Where disks cannot grow, nothing is asked for: a claim asking for less than now, as after the file system
	// overhead changed, stays as it is. The round still says how it ended, as read-only mode counts on every loop to;
	// settings that could not be read are a failure, since the disks may then be ones to grow.
	growable := false
	if s.growth != nil {
		var err error
		if growable, err = s.growth.VolumeGrowthSupported(ctx); err != nil {
			failures["growth settings"] = err
		}
	}
	if !growable {
		s.failures.log(failures)
		return
	}
	// Volumes and root disks each have half of the round, so claims the cluster does not answer for on one side
	// leave the other its turn.
	if err := s.growVolumes(ctx); err != nil {
		failures["volumes"] = err
	}
	if err := s.growRootDisks(ctx); err != nil {
		failures["root disks"] = err
	}
	s.failures.log(failures)
}

func (s *DiskGrowSync) growVolumes(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, diskGrowRound/2)
	defer cancel()
	volumes, err := s.store.ListAllVolumes(ctx)
	if err != nil {
		return err
	}
	return s.provisioner.GrowVolumeDisks(ctx, volumes, volumeToGrow(s.store))
}

func (s *DiskGrowSync) growRootDisks(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, diskGrowRound/2)
	defer cancel()
	vms, err := s.store.ListAllVirtualMachines(ctx)
	if err != nil {
		return err
	}
	return s.provisioner.GrowRootDisks(ctx, vms, vmToGrow(s.store))
}

// writeDiskLarger refuses a grow to a size the disk has already, with how large it is in diskBytes.
func writeDiskLarger(w http.ResponseWriter, code string, disk int64, message string) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": code, "message": message, "diskBytes": disk}})
}
