package httpapi

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// StorageStore keeps how full the storages were and whether they answered, by name, and knows what was given.
type StorageStore interface {
	SaveStorageAnswers(ctx context.Context, at time.Time, answered map[string]bool) error
	ListStorageAnswers(ctx context.Context, storage string, since time.Time) ([]domain.StorageAnswer, error)
	StorageSilences(ctx context.Context) (map[string]domain.StorageSilence, error)
	LastStorageUsage(ctx context.Context) (map[string]domain.StorageUsage, error)
	ListStorageUsage(ctx context.Context, storage string, since time.Time) ([]domain.StorageUsage, error)
	DeleteOldStorageUsage(ctx context.Context, before time.Time) error
	StorageAllocation(ctx context.Context) (projects []domain.ProjectStorage, publicImageBytes int64, err error)
}

// StorageReader says which storages there are. They are there also with an error, as far as they are known. See
// kubevirt.Storages.
type StorageReader interface {
	Storages(ctx context.Context) ([]domain.Storage, error)
}

// StorageAnswerReader asks the storages' servers. What cannot be asked is not in it. See kubevirt.Storages.
type StorageAnswerReader interface {
	Answers(ctx context.Context) (answered map[string]bool, unread map[string]error)
}

// NewStorageAnswerSync writes down whether the storages answer. It is a loop of its own: storage that hangs must not
// hold up what is read of the hosts.
func NewStorageAnswerSync(reader StorageAnswerReader, store StorageStore) *UsageSync {
	return newUsageSync("storage", func(ctx context.Context) (func(context.Context, time.Time) error, map[string]error, error) {
		answered, unread := reader.Answers(ctx)
		return func(ctx context.Context, at time.Time) error {
			if len(answered) == 0 {
				return nil
			}
			return store.SaveStorageAnswers(ctx, at, answered)
		}, unread, nil
	}, func(ctx context.Context, before time.Time) error {
		return store.DeleteOldStorageUsage(ctx, before.Add(domain.VMUsageKept-domain.StorageUsageKept))
	})
}

// storageStoreWait is what the database has after the cluster: a look is answered within 5 seconds.
const storageStoreWait = 1500 * time.Millisecond

var storageRanges = map[string]struct{ length, step time.Duration }{
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 5 * time.Minute},
	"7d":  {7 * 24 * time.Hour, 30 * time.Minute},
}

type storageAnswer struct {
	domain.Storage
	State domain.StorageState  `json:"state"`
	Since *time.Time           `json:"since"` // of noAnswer
	Usage *domain.StorageUsage `json:"usage"` // the last there is, however old; null when none is kept
	// What was given of it, which is known of where VMs' disks are made; null of the others.
	AllocatedBytes *int64 `json:"allocatedBytes"`
}

type storageDetailAnswer struct {
	storageAnswer
	Projects         []domain.ProjectStorage `json:"projects"` // most first
	PublicImageBytes int64                   `json:"publicImageBytes"`
}

type storageUsageAnswer struct {
	From        time.Time                  `json:"from"`
	To          time.Time                  `json:"to"`
	StepSeconds int                        `json:"stepSeconds"`
	Points      []domain.StorageUsagePoint `json:"points"`     // none from before the storage was first read
	TotalBytes  int64                      `json:"totalBytes"` // the latest, for the scale; 0 when not known
}

// registerStorageRoutes has what the storages are, which only admins get to (WithAccounts).
func registerStorageRoutes(router chi.Router, store StorageStore, reader StorageReader) {
	configured := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if store == nil || reader == nil {
				writeError(w, http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED", "monitoring is not available without KubeVirt")
				return
			}
			next(w, r)
		}
	}
	unavailable := func(w http.ResponseWriter, err error) {
		log.Printf("the storages: %v", err)
		writeError(w, http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE", "failed to read how full the storage is")
	}
	// all waits for the cluster first, which has its own limit, and then gives the database its time.
	all := func(r *http.Request) (answers []storageAnswer, projects []domain.ProjectStorage, publicImageBytes int64, err error) {
		storages, err := reader.Storages(r.Context())
		if err != nil {
			log.Printf("read what the storages are: %v", err)
		}
		ctx, cancel := context.WithTimeout(r.Context(), storageStoreWait)
		defer cancel()
		usage, err := store.LastStorageUsage(ctx)
		if err != nil {
			return nil, nil, 0, err
		}
		silences, err := store.StorageSilences(ctx)
		if err != nil {
			return nil, nil, 0, err
		}
		if projects, publicImageBytes, err = store.StorageAllocation(ctx); err != nil {
			return nil, nil, 0, err
		}
		allocated := publicImageBytes
		for _, p := range projects {
			allocated += p.Total()
		}
		now := time.Now()
		for _, storage := range storages {
			answer := storageAnswer{Storage: storage}
			if u, ok := usage[storage.Name]; ok {
				answer.Usage = &u
			}
			answer.State, answer.Since = domain.StorageStateNow(answer.Usage, silences[storage.Name], now)
			if storage.VMDisks {
				answer.AllocatedBytes = &allocated
			}
			answers = append(answers, answer)
		}
		return answers, projects, publicImageBytes, nil
	}

	router.Get("/api/v1/admin/storages", configured(func(w http.ResponseWriter, r *http.Request) {
		storages, _, _, err := all(r)
		if err != nil {
			unavailable(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": storages})
	}))

	router.Get("/api/v1/admin/storages/{storageName}", configured(func(w http.ResponseWriter, r *http.Request) {
		storages, projects, publicImageBytes, err := all(r)
		if err != nil {
			unavailable(w, err)
			return
		}
		for _, storage := range storages {
			if storage.Name != chi.URLParam(r, "storageName") {
				continue
			}
			answer := storageDetailAnswer{storageAnswer: storage, Projects: []domain.ProjectStorage{}}
			if storage.VMDisks {
				answer.Projects, answer.PublicImageBytes = projects, publicImageBytes
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": answer})
			return
		}
		writeError(w, http.StatusNotFound, "STORAGE_NOT_FOUND", "storage not found")
	}))

	// The card of the cluster page, until that shows all storages: how full the one of VMs' disks is, or null when
	// nothing told of it in the last day.
	router.Get("/api/v1/admin/storage", configured(func(w http.ResponseWriter, r *http.Request) {
		storages, _, _, err := all(r)
		if err != nil {
			unavailable(w, err)
			return
		}
		var usage *domain.StorageUsage
		for _, storage := range storages {
			if storage.VMDisks && storage.Usage != nil && time.Since(storage.Usage.At) <= domain.VMUsageKept {
				usage = storage.Usage
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": usage})
	}))

	// A name that is not known has no points.
	router.Get("/api/v1/admin/storages/{storageName}/usage", configured(func(w http.ResponseWriter, r *http.Request) {
		ranged, ok := storageRanges[r.URL.Query().Get("range")]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID_RANGE", "range must be 1h, 24h or 7d")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), vmUsageStoreWait)
		defer cancel()
		from, to := usageRange(time.Now(), ranged.length, ranged.step)
		since := from.Add(-3 * domain.VMUsageEvery)
		name := chi.URLParam(r, "storageName")
		readings, err := store.ListStorageUsage(ctx, name, since)
		var answers []domain.StorageAnswer
		if err == nil {
			answers, err = store.ListStorageAnswers(ctx, name, since)
		}
		if err != nil {
			unavailable(w, err)
			return
		}
		answer := storageUsageAnswer{From: from, To: to, StepSeconds: int(ranged.step / time.Second), Points: []domain.StorageUsagePoint{}}
		first := to
		if len(readings) > 0 {
			first, answer.TotalBytes = readings[0].At, readings[len(readings)-1].TotalBytes
		}
		if len(answers) > 0 && answers[0].At.Before(first) {
			first = answers[0].At
		}
		if first = first.UTC().Truncate(ranged.step); first.After(from) {
			from = first
		}
		if len(readings)+len(answers) > 0 {
			answer.Points = domain.StorageUsagePoints(readings, answers, from, to, ranged.step)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": answer})
	}))
}
