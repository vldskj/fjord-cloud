package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// volumeRestoring is the status of a volume still being filled from its backup.
const volumeRestoring = "Restoring"

// BackupStore is what the backup routes keep in the database.
type BackupStore interface {
	ListBackups(ctx context.Context, projectID string) ([]domain.Backup, error)
	GetBackup(ctx context.Context, projectID string, id string) (domain.Backup, error)
	CreateBackup(ctx context.Context, projectID string, name string, v domain.Volume, createdBy string) (domain.Backup, error)
	MarkBackupDeleting(ctx context.Context, projectID string, id string) error
	CreateVolumeFromBackup(ctx context.Context, projectID string, name string, b domain.Backup) (domain.Volume, error)
	ListVolumesFromBackup(ctx context.Context, projectID string, backupID string) ([]domain.Volume, error)
	CancelRestore(ctx context.Context, projectID string, volumeID string) (domain.Volume, error)
	FailQueuedRestore(ctx context.Context, volumeID string, why string) error
	GetBackupStore(ctx context.Context) (domain.BackupStoreState, error)
}

// Backups are volume backups, when the API has a backup store.
type Backups struct {
	Store BackupStore
	Line  *BackupLine
}

// backupStoreView is what the console is told of the store. Known is false until a check has found the mark this
// database keeps, and whenever the last one did not.
type backupStoreView struct {
	Known      bool       `json:"known"`
	Storage    string     `json:"storage"`
	Stuck      bool       `json:"stuck"`
	StuckSince *time.Time `json:"stuckSince,omitempty"`
	CheckedAt  *time.Time `json:"checkedAt,omitempty"`
	// CheckError, FreeBytes and TotalBytes are for admins only.
	CheckError string `json:"checkError,omitempty"`
	FreeBytes  int64  `json:"freeBytes,omitempty"`
	TotalBytes int64  `json:"totalBytes,omitempty"`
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
		v.CheckError, v.FreeBytes, v.TotalBytes = st.CheckError, st.FreeBytes, st.TotalBytes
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
	case errors.Is(err, storepkg.ErrBackupInUse):
		writeError(w, http.StatusConflict, "BACKUP_IN_USE", "volumes are still being made from this backup")
	case errors.Is(err, storepkg.ErrVolumeAttached):
		writeError(w, http.StatusConflict, "VOLUME_ATTACHED", "detach the volume before backing it up")
	default:
		writeVolumeError(w, 0, err)
	}
}

// registerBackupRoutes serves volume backups. Without a backup store every route answers that there are none.
func registerBackupRoutes(router chi.Router, backups *Backups, store Store, provisioner Provisioner, volumes VolumeStateReader, snapshots SnapshotStateReader, locks *vpcLocks) {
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
		router.Get("/api/v1/admin/backup-store", off)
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
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		if view, err := backups.view(r.Context(), false); err != nil || !view.Known {
			writeError(w, http.StatusServiceUnavailable, "BACKUP_STORE_UNKNOWN", "the backup store has not been checked yet, or the last check failed")
			return
		}
		unlockVolume, ok := lockKey(w, r, locks, "volume/"+request.VolumeID)
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := store.GetVolume(r.Context(), projectID, request.VolumeID)
		if err != nil {
			writeBackupError(w, err)
			return
		}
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
		createdBy := ""
		if u, ok := CurrentUser(r.Context()); ok {
			createdBy = u.ID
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
		if b.Status == domain.BackupReady {
			// Its files are deleted by name of IDs; with a store that cannot be read, or is another one, that could not be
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
		unlock, ok := lockKey(w, r, locks, newKey("volume", projectID, request.Name))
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
		unlockVolume, ok := lockKey(w, r, locks, "volume/"+chi.URLParam(r, "volumeID"))
		if !ok {
			return
		}
		defer unlockVolume()
		v, err := backups.Store.CancelRestore(r.Context(), projectID, chi.URLParam(r, "volumeID"))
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

	router.Get("/api/v1/admin/backup-store", func(w http.ResponseWriter, r *http.Request) {
		view, err := backups.view(r.Context(), true)
		if err != nil {
			writeBackupError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": view})
	})
}
