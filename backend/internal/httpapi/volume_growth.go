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

// currentVolume and currentVM read a row again, as the store has it now.
func currentVolume(store Store) func(context.Context, domain.Volume) (domain.Volume, error) {
	return func(ctx context.Context, v domain.Volume) (domain.Volume, error) {
		return store.GetVolume(ctx, v.ProjectID, v.ID)
	}
}

func currentVM(store Store) func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error) {
	return func(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachine, error) {
		return store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
	}
}

func volumeGrowthAvailable(ctx context.Context, reader VolumeGrowthReader) bool {
	if reader == nil {
		return false
	}
	ok, err := reader.VolumeGrowthSupported(ctx)
	if err != nil {
		log.Printf("check volume growth: %v", err)
	}
	return ok
}

// registerVolumeGrowthRoute serves POST .../volumes/{id}/grow {"sizeGiB": n}. A volume grows while it is available
// or in use, never to a smaller size. The database takes the size within the project's limits first; then the
// cluster is asked for it. When the cluster does not answer, the volume stays grown in the database, growing, and
// DiskGrowSync asks again.
func registerVolumeGrowthRoute(router chi.Router, store Store, provisioner Provisioner, reader VolumeStateReader, growth VolumeGrowthReader, locks *vpcLocks) {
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
		if !volumeGrowthAvailable(r.Context(), growth) {
			writeError(w, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE", "the storage class of this cluster does not let disks grow")
			return
		}
		projectID, volumeID := chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")
		unlock, ok := lockKey(w, r, locks, "volume/"+volumeID)
		if !ok {
			return
		}
		defer unlock()
		v, err := store.GetVolume(r.Context(), projectID, volumeID)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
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
// disk grows, running or stopped, once it is made, never while it is reverted or the VM deleted.
func registerRootDiskGrowthRoute(router chi.Router, store Store, provisioner Provisioner, status StatusReader, growth VolumeGrowthReader, locks *vpcLocks) {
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
		if !volumeGrowthAvailable(r.Context(), growth) {
			writeError(w, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE", "the storage class of this cluster does not let disks grow")
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlock, ok := lockKey(w, r, locks, "vm/"+vmID)
		if !ok {
			return
		}
		defer unlock()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if !refuseWhileVMDeleting(w, vm) || !refuseWhileVMReverting(w, vm) {
			return
		}
		detail, err := status.GetVirtualMachineDetail(r.Context(), vm)
		if err != nil {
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

func (s *DiskGrowSync) round(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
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
	volumes, err := s.store.ListAllVolumes(ctx)
	if err == nil {
		err = s.provisioner.GrowVolumeDisks(ctx, volumes, func(ctx context.Context, v domain.Volume) (domain.Volume, error) {
			return s.store.GetVolume(ctx, v.ProjectID, v.ID)
		})
	}
	if err != nil {
		failures["volumes"] = err
	}
	vms, err := s.store.ListAllVirtualMachines(ctx)
	if err == nil {
		err = s.provisioner.GrowRootDisks(ctx, vms, func(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachine, error) {
			return s.store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
		})
	}
	if err != nil {
		failures["root disks"] = err
	}
	s.failures.log(failures)
}

// writeDiskLarger refuses a grow to a size the disk has already, with how large it is in diskBytes.
func writeDiskLarger(w http.ResponseWriter, code string, disk int64, message string) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": code, "message": message, "diskBytes": disk}})
}
