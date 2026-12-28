package httpapi

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// StorageStore keeps whether the storage answered, and knows how full it was and what was given of it.
type StorageStore interface {
	SaveStorageAnswer(ctx context.Context, at time.Time, answered bool) error
	ListStorageAnswers(ctx context.Context, since time.Time) ([]domain.StorageAnswer, error)
	StorageSilence(ctx context.Context) (domain.StorageSilence, error)
	ListStorageUsage(ctx context.Context, since time.Time) ([]domain.StorageUsage, error)
	DeleteOldStorageUsage(ctx context.Context, before time.Time) error
	StorageAllocation(ctx context.Context) (projects []domain.ProjectStorage, publicImageBytes int64, err error)
}

// StorageClassReader says what the storage is. See kubevirt.StatusReader.
type StorageClassReader interface {
	StorageClass(ctx context.Context) (domain.StorageClass, error)
}

// StorageAnswerReader asks the storage's server, or returns nil when it cannot be asked. See kubevirt.StatusReader.
type StorageAnswerReader interface {
	StorageAnswers(ctx context.Context) (*bool, error)
}

// storageClassWait is how long the page waits for the cluster to say what the storage is. The rest is worth showing
// without.
const storageClassWait = 3 * time.Second

// NewStorageAnswerSync writes down whether the storage answers. It is a loop of its own: storage that hangs must not
// hold up what is read of the hosts.
func NewStorageAnswerSync(reader StorageAnswerReader, store StorageStore) *UsageSync {
	return newUsageSync("storage", func(ctx context.Context) (func(context.Context, time.Time) error, map[string]error, error) {
		answered, err := reader.StorageAnswers(ctx)
		return func(ctx context.Context, at time.Time) error {
			if answered == nil {
				return nil
			}
			return store.SaveStorageAnswer(ctx, at, *answered)
		}, nil, err
	}, func(ctx context.Context, before time.Time) error {
		return store.DeleteOldStorageUsage(ctx, before.Add(domain.VMUsageKept-domain.StorageUsageKept))
	})
}

var storageRanges = map[string]struct{ length, step time.Duration }{
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 5 * time.Minute},
	"7d":  {7 * 24 * time.Hour, 30 * time.Minute},
}

type storageAnswer struct {
	Class *domain.StorageClass `json:"class"` // null when the cluster did not say
	State domain.StorageState  `json:"state"`
	Since *time.Time           `json:"since"` // of noAnswer
	Usage *domain.StorageUsage `json:"usage"` // the last there is, however old; null when none is kept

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

// registerStorageRoutes has the page of the storage, which only admins get to (WithAccounts).
func registerStorageRoutes(router chi.Router, usage HostUsageStore, store StorageStore, class StorageClassReader) {
	configured := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if usage == nil || store == nil || class == nil {
				writeError(w, http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED", "monitoring is not available without KubeVirt")
				return
			}
			next(w, r)
		}
	}
	unavailable := func(w http.ResponseWriter, err error) {
		log.Printf("the storage: %v", err)
		writeError(w, http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE", "failed to read how full the storage is")
	}

	router.Get("/api/v1/admin/storage/detail", configured(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), vmUsageStoreWait)
		defer cancel()
		var answer storageAnswer
		var reading crash.Group
		reading.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, storageClassWait)
			defer cancel()
			if c, err := class.StorageClass(ctx); err != nil {
				log.Printf("read what the storage is: %v", err)
			} else {
				answer.Class = &c
			}
		})
		err := func() (err error) {
			if answer.Usage, err = usage.LastStorageUsage(ctx); err != nil {
				return err
			}
			silence, err := store.StorageSilence(ctx)
			if err != nil {
				return err
			}
			answer.State, answer.Since = domain.StorageStateNow(answer.Usage, silence, time.Now())
			answer.Projects, answer.PublicImageBytes, err = store.StorageAllocation(ctx)
			return err
		}()
		reading.Wait()
		if err != nil {
			unavailable(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": answer})
	}))

	router.Get("/api/v1/admin/storage/usage", configured(func(w http.ResponseWriter, r *http.Request) {
		ranged, ok := storageRanges[r.URL.Query().Get("range")]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID_RANGE", "range must be 1h, 24h or 7d")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), vmUsageStoreWait)
		defer cancel()
		from, to := usageRange(time.Now(), ranged.length, ranged.step)
		since := from.Add(-3 * domain.VMUsageEvery)
		readings, err := store.ListStorageUsage(ctx, since)
		var answers []domain.StorageAnswer
		if err == nil {
			answers, err = store.ListStorageAnswers(ctx, since)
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
