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

// registerRevertRoutes serves reverting a detached volume to one of its snapshots. The revert makes a new
// disk from the snapshot beside the old one; reading the volume later moves it onto the new disk once that
// is ready, or ends the revert and keeps the old disk if it failed. Revert takes the volume's lock and then
// the snapshot's, after any VM lock, like the other volume routes.
// diskInTheWay answers a revert whose new disk was in the cluster already, made by something else: it is left as it
// is, and every try is refused the same way until a person looks.
const diskInTheWay = "a disk the database does not know is in the way of the new disk; it is left as it is. Ask an administrator to look at it"

func registerRevertRoutes(router chi.Router, store Store, provisioner Provisioner, volumes VolumeStateReader, snapshots SnapshotStateReader, locks *vpcLocks) {
	const base = "/api/v1/projects/{projectID}/volumes/{volumeID}/revert"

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
		projectID, volumeID := chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")
		unlock, ok := takeLock(w, r, locks, volumeLock(projectID, volumeID))
		if !ok {
			return
		}
		defer unlock()
		v, err := store.GetVolume(r.Context(), projectID, volumeID)
		if err != nil {
			writeVolumeError(w, 0, err)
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
		if s.VolumeID != v.ID {
			writeError(w, http.StatusBadRequest, "SNAPSHOT_OF_OTHER_VOLUME", "a volume reverts only to its own snapshots")
			return
		}
		auditDetail(w, "snapshot:"+detailName(s.Name))
		if v.VMID != "" {
			writeError(w, http.StatusConflict, "VOLUME_ATTACHED", "detach the volume before reverting it")
			return
		}
		if v.RevertingTo != "" {
			writeError(w, http.StatusConflict, "VOLUME_REVERTING", "the volume is being reverted to a snapshot")
			return
		}
		read, ok := volumeStateToChange(r.Context(), w, volumes, v)
		if !ok {
			return
		}
		if st := read.Status; st != kubevirt.VolumeAvailable {
			writeError(w, http.StatusConflict, "VOLUME_NOT_AVAILABLE", "the volume is "+st+"; revert it once it is available")
			return
		}
		// A snapshot still copying the volume, or failed and maybe still copying, reads the disk the revert
		// would remove.
		if !refuseWhileSnapshotting(w, r, store, snapshots, projectID, []string{v.ID}) {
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
		v, err = store.StartRevert(r.Context(), projectID, volumeID, s.ID, func(cur domain.Volume) error {
			clusterErr = provisioner.CreateRevertDisk(r.Context(), cur)
			return clusterErr
		})
		if err != nil {
			if errors.Is(clusterErr, kubevirt.ErrMadeElsewhere) {
				log.Printf("revert volume %s to %s: %v", volumeID, s.ID, err)
				writeError(w, http.StatusConflict, "REVERT_DISK_IN_THE_WAY", diskInTheWay)
				return
			}
			if clusterErr != nil {
				log.Printf("revert volume %s to %s: %v", volumeID, s.ID, err)
				writeError(w, http.StatusBadGateway, "REVERT_FAILED", "the cluster could not start making the volume's new disk")
				return
			}
			writeVolumeError(w, 0, err)
			return
		}
		v.Status = kubevirt.VolumeReverting
		writeJSON(w, http.StatusAccepted, map[string]any{"data": v})
	})

	router.Delete(base, func(w http.ResponseWriter, r *http.Request) {
		projectID, volumeID := chi.URLParam(r, "projectID"), chi.URLParam(r, "volumeID")
		unlock, ok := takeLock(w, r, locks, volumeLock(projectID, volumeID))
		if !ok {
			return
		}
		defer unlock()
		v, err := store.GetVolume(r.Context(), projectID, volumeID)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if v.RevertingTo == "" {
			writeError(w, http.StatusConflict, "VOLUME_NOT_REVERTING", "the volume is not being reverted")
			return
		}
		if err := provisioner.DeleteRevertDisk(r.Context(), v); err != nil {
			log.Printf("cancel revert of %s: %v", volumeID, err)
			writeError(w, http.StatusBadGateway, "REVERT_CANCEL_FAILED", "the cluster could not remove the new disk; try again")
			return
		}
		if err := store.EndRevert(r.Context(), projectID, volumeID, v.RevertDisk, ""); err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// settleReverts reads the volumes' states until ctx ends, finishes the reverts whose new disk is ready,
// ends the ones whose new disk failed and removes stale disks. It returns the states it read, whether it could read
// them (true with no reader or no volumes: nothing was left unread), and whether it changed any volume, in which case
// the caller reads the volumes again. A state that was not read settles nothing.
func settleReverts(ctx context.Context, store Store, provisioner Provisioner, reader VolumeStateReader, locks *vpcLocks, projectID string, volumes []domain.Volume) (map[string]kubevirt.VolumeState, bool, bool) {
	if reader == nil || len(volumes) == 0 {
		return nil, true, false
	}
	states, err := readVolumeStates(ctx, reader, volumes)
	if err != nil {
		log.Printf("read volume states: %v", err)
		fullLookOf(ctx).couldNotRead(fmt.Errorf("read volume states: %w", err))
		return nil, false, false
	}
	wait, cancel := context.WithTimeout(ctx, settleWait)
	defer cancel()
	changed := false
	for _, v := range volumes {
		st := states[v.ID]
		reverted := v.RevertingTo != "" && (st.Revert == kubevirt.RevertSucceeded || st.Revert == kubevirt.RevertFailed)
		if !reverted && len(st.StaleDisks) == 0 {
			continue
		}
		if settle(wait, locks, volumeLock(projectID, v.ID), func(ctx context.Context) (bool, error) {
			// The revert first: a stale disk that does not go must not hold it up.
			done, err := false, error(nil)
			if reverted {
				done, err = settleRevert(ctx, store, provisioner, locks, projectID, v, st)
			}
			if len(st.StaleDisks) > 0 {
				err = errors.Join(err, removeStaleDisks(ctx, store, provisioner, locks, projectID, v.ID, st.StaleDisks))
			}
			return done, err
		}) {
			changed = true
		}
	}
	return states, true, changed
}

// removeStaleDisks removes disks the volume neither uses nor is making. It reads the volume again under its
// lock, since every disk is made under that lock: a disk a revert made after the states were read is then
// the volume's reverting disk and is kept. Unlike a VM's, a volume's ID is not given to another one made under
// its name (store.newVolumeID), so what was read is of this volume.
func removeStaleDisks(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, volumeID string, stale []int) error {
	unlock, err := locks.lock(ctx, volumeLock(projectID, volumeID))
	if err != nil {
		return fmt.Errorf("wait for volume %s: %w", volumeID, err)
	}
	defer unlock()
	v, err := store.GetVolume(ctx, projectID, volumeID)
	if errors.Is(err, storepkg.ErrVolumeNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read volume %s: %w", volumeID, err)
	}
	var errs []error
	for _, generation := range stale {
		// A disk numbered past what the database knows came after it, as after a restored backup.
		if generation == v.DiskGeneration || (v.RevertingTo != "" && generation == v.RevertDisk) || generation > max(v.DiskGeneration, v.RevertDisk) {
			continue
		}
		if err := provisioner.DeleteVolumeDisk(ctx, v, generation); err != nil {
			errs = append(errs, fmt.Errorf("remove volume %s's stale disk %d: %w", volumeID, generation, err))
		}
	}
	return errors.Join(errs...)
}

// settleRevert says whether the volume is another now. It is also when another request that read the same state was
// first, or a cancel; that is then no error.
func settleRevert(ctx context.Context, store Store, provisioner Provisioner, locks *vpcLocks, projectID string, v domain.Volume, st kubevirt.VolumeState) (bool, error) {
	unlock, err := locks.lock(ctx, volumeLock(projectID, v.ID))
	if err != nil {
		return false, fmt.Errorf("wait for volume %s: %w", v.ID, err)
	}
	defer unlock()
	if st.Revert == kubevirt.RevertSucceeded {
		old, err := store.FinishRevert(ctx, projectID, v.ID, v.RevertDisk)
		if errors.Is(err, storepkg.ErrRevertChanged) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("finish revert of %s: %w", v.ID, err)
		}
		// The volume is on its new disk now. If this fails, the old disk is found stale on a later read.
		if err := provisioner.DeleteVolumeDisk(ctx, old, old.DiskGeneration); err != nil {
			return true, fmt.Errorf("remove volume %s's old disk %d: %w", v.ID, old.DiskGeneration, err)
		}
		return true, nil
	}
	message := st.Message
	if message == "" {
		message = "the cluster could not make the new disk"
	}
	if err := store.EndRevert(ctx, projectID, v.ID, v.RevertDisk, message); errors.Is(err, storepkg.ErrRevertChanged) {
		return true, nil
	} else if err != nil {
		return false, fmt.Errorf("end failed revert of %s: %w", v.ID, err)
	}
	if err := provisioner.DeleteRevertDisk(ctx, v); err != nil {
		return true, fmt.Errorf("remove failed revert disk of %s: %w", v.ID, err)
	}
	return true, nil
}
