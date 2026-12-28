package httpapi

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// VMMover moves running VMs between hosts in the cluster.
type VMMover interface {
	Look(ctx context.Context, move domain.VMMove) (domain.VMMoveLook, error)
	Ask(ctx context.Context, move domain.VMMove) error
	TakeBack(ctx context.Context, moveID string) error
}

// VMMoveStore keeps the moves.
type VMMoveStore interface {
	StartVMMove(ctx context.Context, vm domain.VirtualMachine, fromHost, chosenHost, requestedBy string) (domain.VMMove, error)
	StopVMMoveOf(ctx context.Context, vmID, reason string) (domain.VMMove, error)
	ListVMMoves(ctx context.Context, since time.Time) ([]domain.VMMove, error)
	VMMoving(ctx context.Context, vmID string) (bool, error)
	ListUnendedVMMoves(ctx context.Context) ([]domain.VMMove, error)
	StopVMMove(ctx context.Context, id, reason string) (domain.VMMove, error)
	RecordVMMove(ctx context.Context, id string, step domain.VMMoveStep) error
}

// VMMoveSync carries the moves of VMs to other hosts through. All it knows is in the database and the cluster, so an
// API that starts anew goes on with them.
type VMMoveSync struct {
	store    VMMoveStore
	mover    VMMover
	now      func() time.Time
	retries  syncRetries
	failures failureLog
}

func NewVMMoveSync(store VMMoveStore, mover VMMover) *VMMoveSync {
	return &VMMoveSync{store: store, mover: mover, now: time.Now, failures: failureLog{loop: "vm moves", logged: map[string]time.Time{}}}
}

// Run goes over the moves once and then at every interval until ctx ends.
func (s *VMMoveSync) Run(ctx context.Context, every time.Duration) {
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

func (s *VMMoveSync) round(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	moves, err := s.store.ListUnendedVMMoves(listCtx)
	if err != nil {
		s.failures.log(map[string]error{"list": err})
		return
	}
	round := s.retries.begin(s.now())
	inGroups(moves, func(m domain.VMMove) string { return m.ID }, func(m domain.VMMove) {
		_ = round.try("move "+m.VMID, func() error { return s.step(ctx, m) })
	})
	s.failures.log(round.end())
}

// step takes a move one step on. What is asked of the cluster can be asked again, so a step cut short is done over.
func (s *VMMoveSync) step(ctx context.Context, m domain.VMMove) error {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	look, err := s.mover.Look(ctx, m)
	if err != nil {
		return fmt.Errorf("look: %w", err)
	}
	step := m.Next(look, s.now())
	switch {
	case step.Ask:
		if err := s.mover.Ask(ctx, m); err != nil {
			// Kept for the admin, who sees it if the cluster refuses until it is too late to begin. The cluster may have
			// taken all of ctx's time.
			if m.Detail != err.Error() {
				keep, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
				defer cancel()
				if err := s.store.RecordVMMove(keep, m.ID, domain.VMMoveStep{State: m.State, Detail: err.Error()}); err != nil {
					log.Printf("record why %s is not moved yet: %v", m.VMID, err)
				}
			}
			return fmt.Errorf("ask: %w", err)
		}
	case step.TakeBack:
		// Written down first: once the cluster has let go of the move, nothing there tells why.
		if _, err := s.store.StopVMMove(ctx, m.ID, step.Stopping); err != nil {
			return fmt.Errorf("record why it is given up: %w", err)
		}
		if err := s.mover.TakeBack(ctx, m.ID); err != nil {
			return fmt.Errorf("take back: %w", err)
		}
	}
	if step.State == m.State {
		return nil
	}
	return s.store.RecordVMMove(ctx, m.ID, step)
}
