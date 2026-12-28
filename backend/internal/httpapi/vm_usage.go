package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMUsageStore keeps what VMs used.
type VMUsageStore interface {
	SaveVMUsage(ctx context.Context, at time.Time, samples []domain.VMUsageSample) error
	ListVMUsage(ctx context.Context, projectID, vmID string, since time.Time) ([]domain.VMUsageReading, error)
	DeleteOldVMUsage(ctx context.Context, before time.Time) error
}

// VMUsageReader reads what the running VMs have used, all of them at once. See kubevirt.UsageReader.
type VMUsageReader interface {
	VirtualMachineUsage(ctx context.Context) (samples []domain.VMUsageSample, unread map[string]error, err error)
}

// How long a round may take: reading the cluster and writing to the database, together less than a minute. The database
// is asked for one thing at a time, so the loop uses one connection however slow it is.
const (
	vmUsageReadWait  = 25 * time.Second
	vmUsageStoreWait = 12 * time.Second
)

// UsageSync writes down what is used, once a round. Nothing waits for it: a round that fails is one that nobody read.
type UsageSync struct {
	// read returns what writes down what it read; unread is what of it could not be, by name.
	read      func(ctx context.Context) (save func(ctx context.Context, at time.Time) error, unread map[string]error, err error)
	deleteOld func(ctx context.Context, before time.Time) error
	first     time.Duration // how long the first round waits
	failures  failureLog
	cleaned   time.Time // when old usage was last deleted
	now       func() time.Time
}

func newUsageSync(name string, read func(context.Context) (func(context.Context, time.Time) error, map[string]error, error), deleteOld func(context.Context, time.Time) error) *UsageSync {
	return &UsageSync{read: read, deleteOld: deleteOld, now: time.Now, failures: failureLog{loop: name, logged: map[string]time.Time{}}}
}

// NewVMUsageSync writes down what the VMs use.
func NewVMUsageSync(reader VMUsageReader, store VMUsageStore) *UsageSync {
	return newUsageSync("vm usage", func(ctx context.Context) (func(context.Context, time.Time) error, map[string]error, error) {
		samples, unread, err := reader.VirtualMachineUsage(ctx)
		return func(ctx context.Context, at time.Time) error { return store.SaveVMUsage(ctx, at, samples) }, unread, err
	}, store.DeleteOldVMUsage)
}

// Run reads once, after first, and then at every interval until ctx ends.
func (s *UsageSync) Run(ctx context.Context, every time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(s.first):
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *UsageSync) round(ctx context.Context) {
	failures := map[string]error{}
	defer func() { s.failures.note(failures) }()
	at := s.now().Truncate(time.Microsecond) // as exact as PostgreSQL
	readCtx, cancel := context.WithTimeout(ctx, vmUsageReadWait)
	defer cancel()
	save, unread, err := s.read(readCtx)
	for what, err := range unread {
		failures["read "+what] = err
	}
	if err != nil {
		failures["read"] = err
	} else {
		saveCtx, cancel := context.WithTimeout(ctx, vmUsageStoreWait)
		defer cancel()
		if err := save(saveCtx, at); err != nil {
			failures["save"] = err
		}
	}
	if at.Sub(s.cleaned) < time.Hour || failures["save"] != nil {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ctx, vmUsageStoreWait)
	defer cancel()
	if err := s.deleteOld(cleanCtx, at.Add(-domain.VMUsageKept)); err != nil {
		failures["delete old usage"] = err
		return
	}
	s.cleaned = at
}

// vmUsageRanges are what can be asked for, each with the step that its averages are over.
var vmUsageRanges = map[string]struct{ length, step time.Duration }{
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 5 * time.Minute},
}

type vmUsageAnswer struct {
	From        time.Time             `json:"from"`
	To          time.Time             `json:"to"`
	StepSeconds int                   `json:"stepSeconds"`
	Points      []domain.VMUsagePoint `json:"points"` // none from before the VM was made
}

func registerVMUsageRoutes(router chi.Router, store Store, usage VMUsageStore) {
	router.Get("/api/v1/projects/{projectID}/vms/{vmID}/usage", func(w http.ResponseWriter, r *http.Request) {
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
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		vm, err := store.GetVirtualMachine(ctx, projectID, vmID)
		if errors.Is(err, storepkg.ErrNotFound) {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		var answer vmUsageAnswer
		if err == nil {
			answer, err = readVMUsage(ctx, usage, vm, time.Now(), ranged.length, ranged.step)
		}
		if err != nil {
			log.Printf("usage of VM %s: %v", vmID, err)
			writeError(w, http.StatusInternalServerError, "VM_USAGE_UNAVAILABLE", "failed to read what the virtual machine used")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": answer})
	})
}

// usageRange is the last length in whole steps. It ends where a round has surely been written if all is well, so that
// the last step is not empty for being too new.
func usageRange(now time.Time, length, step time.Duration) (from, to time.Time) {
	to = now.UTC().Add(-domain.VMUsageEvery - vmUsageReadWait).Truncate(step)
	return to.Add(-length), to
}

// readVMUsage reads the last length of a VM's usage.
func readVMUsage(ctx context.Context, usage VMUsageStore, vm domain.VirtualMachine, now time.Time, length, step time.Duration) (vmUsageAnswer, error) {
	from, to := usageRange(now, length, step)
	answer := vmUsageAnswer{From: from, To: to, StepSeconds: int(step / time.Second)}
	readings, err := usage.ListVMUsage(ctx, vm.ProjectID, vm.ID, from.Add(-3*domain.VMUsageEvery))
	if err != nil {
		return answer, fmt.Errorf("list readings: %w", err)
	}
	if made := vm.CreatedAt.UTC().Truncate(step); made.After(from) {
		from = made
	}
	answer.Points = domain.VMUsagePoints(readings, from, to, step)
	return answer, nil
}
