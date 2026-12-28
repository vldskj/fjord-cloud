package httpapi

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// HostUsageStore keeps what the hosts used.
type HostUsageStore interface {
	SaveHostUsage(ctx context.Context, at time.Time, samples []domain.HostUsageSample, storage *domain.StorageUsage) error
	// ListHostUsage has the readings of a host, or of all when host is empty, by host and time.
	ListHostUsage(ctx context.Context, host string, since time.Time) ([]domain.HostUsageReading, error)
	LastStorageUsage(ctx context.Context) (*domain.StorageUsage, error)
	DeleteOldHostUsage(ctx context.Context, before time.Time) error
}

// HostUsageReader reads what the hosts use, all of them at once. See kubevirt.HostUsageReader.
type HostUsageReader interface {
	HostUsage(ctx context.Context) (samples []domain.HostUsageSample, storage *domain.StorageUsage, unread map[string]error, err error)
}

// hostUsageFirst is when the hosts are read first. By then the API has looked at them twice (kubevirt.WatchHosts), 12
// seconds apart, and knows one whose clock is slow from one that does not answer.
const hostUsageFirst = 20 * time.Second

// NewHostUsageSync writes down what the hosts use, as NewVMUsageSync does for VMs. It is a loop of its own, so that
// neither waits for the other.
func NewHostUsageSync(reader HostUsageReader, store HostUsageStore) *UsageSync {
	sync := newUsageSync("host usage", func(ctx context.Context) (func(context.Context, time.Time) error, map[string]error, error) {
		samples, storage, unread, err := reader.HostUsage(ctx)
		return func(ctx context.Context, at time.Time) error { return store.SaveHostUsage(ctx, at, samples, storage) }, unread, err
	}, store.DeleteOldHostUsage)
	sync.first = hostUsageFirst
	return sync
}

// usageOfHosts returns what each host uses now, by name. Without it the hosts are still worth showing.
func usageOfHosts(ctx context.Context, usage HostUsageStore, host string) map[string]*domain.HostUsage {
	if usage == nil {
		return nil
	}
	now := time.Now()
	readings, err := usage.ListHostUsage(ctx, host, now.Add(-5*domain.VMUsageEvery))
	if err != nil {
		log.Printf("read what the hosts use: %v", err)
		return nil
	}
	byHost := map[string][]domain.HostUsageReading{}
	for _, reading := range readings {
		byHost[reading.Host] = append(byHost[reading.Host], reading)
	}
	used := map[string]*domain.HostUsage{}
	for name, readings := range byHost {
		used[name] = domain.HostUsageNow(readings, now)
	}
	return used
}

type hostUsageAnswer struct {
	From        time.Time               `json:"from"`
	To          time.Time               `json:"to"`
	StepSeconds int                     `json:"stepSeconds"`
	Points      []domain.HostUsagePoint `json:"points"` // none from before the host was first read
	// The latest that are known, for the scales; 0 when none is.
	MemoryTotalBytes int64 `json:"memoryTotalBytes"`
	DiskTotalBytes   int64 `json:"diskTotalBytes"`
}

// registerHostUsageRoutes has what the hosts and the storage used, which only admins get to (WithAccounts).
func registerHostUsageRoutes(router chi.Router, usage HostUsageStore) {
	router.Get("/api/v1/admin/hosts/{hostName}/usage", func(w http.ResponseWriter, r *http.Request) {
		if usage == nil {
			writeError(w, http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED", "monitoring is not available without KubeVirt")
			return
		}
		ranged, ok := vmUsageRanges[r.URL.Query().Get("range")]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID_RANGE", "range must be 1h or 24h")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), vmUsageStoreWait)
		defer cancel()
		from, to := usageRange(time.Now(), ranged.length, ranged.step)
		readings, err := usage.ListHostUsage(ctx, hostNameParam(r), from.Add(-3*domain.VMUsageEvery))
		if err != nil {
			log.Printf("usage of host %s: %v", hostNameParam(r), err)
			writeError(w, http.StatusInternalServerError, "HOST_USAGE_UNAVAILABLE", "failed to read what the host used")
			return
		}
		answer := hostUsageAnswer{From: from, To: to, StepSeconds: int(ranged.step / time.Second), Points: []domain.HostUsagePoint{}}
		if len(readings) > 0 {
			if first := readings[0].At.UTC().Truncate(ranged.step); first.After(from) {
				from = first
			}
			answer.Points = domain.HostUsagePoints(readings, from, to, ranged.step)
		}
		for _, reading := range readings {
			if reading.MemoryTotal != nil {
				answer.MemoryTotalBytes = *reading.MemoryTotal
			}
			if reading.DiskTotal != nil {
				answer.DiskTotalBytes = *reading.DiskTotal
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": answer})
	})

	// data is null when no host told of the storage in the last day.
	router.Get("/api/v1/admin/storage", func(w http.ResponseWriter, r *http.Request) {
		if usage == nil {
			writeError(w, http.StatusNotImplemented, "MONITORING_NOT_CONFIGURED", "monitoring is not available without KubeVirt")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), vmUsageStoreWait)
		defer cancel()
		storage, err := usage.LastStorageUsage(ctx)
		if err != nil {
			log.Printf("usage of the storage: %v", err)
			writeError(w, http.StatusInternalServerError, "STORAGE_USAGE_UNAVAILABLE", "failed to read how full the storage is")
			return
		}
		if storage != nil && time.Since(storage.At) > domain.VMUsageKept {
			storage = nil
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": storage})
	})
}

func hostNameParam(r *http.Request) string { return chi.URLParam(r, "hostName") }
