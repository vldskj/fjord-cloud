package httpapi

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VolumeGrowthReader says whether volumes' disks can grow: the storage class they are made on lets them.
type VolumeGrowthReader interface {
	VolumeGrowthSupported(ctx context.Context) (bool, error)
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
// VolumeGrowSync asks again.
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
		grown, err := store.GrowVolume(r.Context(), projectID, volumeID, int64(request.SizeGiB)<<30)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		if err := provisioner.GrowVolumeDisks(r.Context(), []domain.Volume{grown}); err != nil {
			log.Printf("grow volume %s: %v; asked again later", grown.ID, err)
		}
		grown.Status, grown.Growing = v.Status, true
		writeJSON(w, http.StatusAccepted, map[string]any{"data": grown})
	})
}

// VolumeGrowSync asks the cluster again for the size of every volume whose disk asks for less: a grow whose request
// failed, or never went out because the API stopped between the database and the cluster.
type VolumeGrowSync struct {
	store interface {
		ListAllVolumes(context.Context) ([]domain.Volume, error)
	}
	provisioner interface {
		GrowVolumeDisks(context.Context, []domain.Volume) error
	}
	failures failureLog
}

func NewVolumeGrowSync(store interface {
	ListAllVolumes(context.Context) ([]domain.Volume, error)
}, provisioner interface {
	GrowVolumeDisks(context.Context, []domain.Volume) error
}) *VolumeGrowSync {
	return &VolumeGrowSync{store: store, provisioner: provisioner, failures: failureLog{"volume grow sync", map[string]time.Time{}}}
}

func (s *VolumeGrowSync) Run(ctx context.Context, every time.Duration) {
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

func (s *VolumeGrowSync) round(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	failures := map[string]error{}
	volumes, err := s.store.ListAllVolumes(ctx)
	if err == nil {
		err = s.provisioner.GrowVolumeDisks(ctx, volumes)
	}
	if err != nil {
		failures["grow"] = err
	}
	s.failures.log(failures)
}
