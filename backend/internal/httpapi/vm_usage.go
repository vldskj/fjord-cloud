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

// VMUsageSync writes down what the VMs use. Nothing waits for it: a round that fails is one that nobody read.
type VMUsageSync struct {
	reader   VMUsageReader
	store    VMUsageStore
	failures failureLog
	cleaned  time.Time // when old usage was last deleted
	now      func() time.Time
}

func NewVMUsageSync(reader VMUsageReader, store VMUsageStore) *VMUsageSync {
	return &VMUsageSync{reader: reader, store: store, now: time.Now, failures: failureLog{loop: "vm usage", logged: map[string]time.Time{}}}
}

// Run reads once and then at every interval until ctx ends.
func (s *VMUsageSync) Run(ctx context.Context, every time.Duration) {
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

func (s *VMUsageSync) round(ctx context.Context) {
	failures := map[string]error{}
	defer func() { s.failures.note(failures) }()
	at := s.now().Truncate(time.Microsecond) // as exact as PostgreSQL
	readCtx, cancel := context.WithTimeout(ctx, vmUsageReadWait)
	defer cancel()
	samples, unread, err := s.reader.VirtualMachineUsage(readCtx)
	for node, err := range unread {
		failures["read "+node] = err
	}
	if err != nil {
		failures["read"] = err
	} else {
		saveCtx, cancel := context.WithTimeout(ctx, vmUsageStoreWait)
		defer cancel()
		if err := s.store.SaveVMUsage(saveCtx, at, samples); err != nil {
			failures["save"] = err
		}
	}
	if at.Sub(s.cleaned) < time.Hour || failures["save"] != nil {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ctx, vmUsageStoreWait)
	defer cancel()
	if err := s.store.DeleteOldVMUsage(cleanCtx, at.Add(-domain.VMUsageKept)); err != nil {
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

// readVMUsage reads the last length of a VM's usage in whole steps. It ends where a round has surely been written if
// all is well, so that the last step is not empty for being too new.
func readVMUsage(ctx context.Context, usage VMUsageStore, vm domain.VirtualMachine, now time.Time, length, step time.Duration) (vmUsageAnswer, error) {
	to := now.UTC().Add(-domain.VMUsageEvery - vmUsageReadWait).Truncate(step)
	from := to.Add(-length)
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
