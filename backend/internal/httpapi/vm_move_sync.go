package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMMover moves running VMs between hosts in the cluster.
type VMMover interface {
	Look(ctx context.Context, move domain.VMMove) (domain.VMMoveLook, error)
	Ask(ctx context.Context, move domain.VMMove) error
	TakeBack(ctx context.Context, moveID string) error
	// LookAtRestart and Restart are for a move that turns the VM off and on again.
	LookAtRestart(ctx context.Context, vmID string) (domain.VMRestartLook, error)
	Restart(ctx context.Context, move domain.VMMove, act string) error
	// FailedDisk names a disk of the VM that keeps it from starting again; empty when there is none.
	FailedDisk(ctx context.Context, vmID string) (string, error)
}

// VMMoveStore keeps the moves.
type VMMoveStore interface {
	StartVMMove(ctx context.Context, vm domain.VirtualMachine, fromHost, chosenHost string, restarts bool, requestedBy string) (domain.VMMove, error)
	GetVMMove(ctx context.Context, id string) (domain.VMMove, error)
	UserStopsVM(ctx context.Context, vmID string) error
	StopVMMoveOf(ctx context.Context, vmID, reason string) (domain.VMMove, error)
	ListVMMoves(ctx context.Context, since time.Time) ([]domain.VMMove, error)
	VMMoving(ctx context.Context, vmID string) (moving, restarts bool, err error)
	ListUnendedVMMoves(ctx context.Context) ([]domain.VMMove, error)
	StopVMMove(ctx context.Context, id, reason string) (domain.VMMove, error)
	RecordVMMove(ctx context.Context, id string, step domain.VMMoveStep) error
}

// VMMoveSync carries the moves of VMs to other hosts through. All it knows is in the database and the cluster, so an
// API that starts anew goes on with them.
type VMMoveSync struct {
	store    VMMoveStore
	mover    VMMover
	vms      vmReader
	locks    *vpcLocks
	now      func() time.Time
	retries  syncRetries
	failures failureLog
}

type vmReader interface {
	GetVirtualMachine(ctx context.Context, projectID, vmID string) (domain.VirtualMachine, error)
}

// NewVMMoveSync is for moves that a router was made with, whose locks it shares.
func NewVMMoveSync(moves *VMMoves, vms vmReader) *VMMoveSync {
	return &VMMoveSync{store: moves.Store, mover: moves.Mover, vms: vms, locks: moves.locks, now: time.Now, failures: failureLog{loop: "vm moves", logged: map[string]time.Time{}}}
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
		_ = round.try("move "+m.VMID, func() error {
			if m.Restarts {
				return s.stepRestart(ctx, m)
			}
			return s.step(ctx, m)
		})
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

// stepRestart takes a move by a restart one step on, under the VM's lock: what its user or a delete does comes before or
// after the step, and is seen by it.
func (s *VMMoveSync) stepRestart(ctx context.Context, m domain.VMMove) error {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	wait, stop := context.WithTimeout(ctx, briefWait)
	defer stop()
	unlock, err := s.locks.lock(wait, vmLock(m.ProjectID, m.VMID))
	if err != nil {
		return nil // another change is under way; the next round comes soon
	}
	defer unlock()
	m, err = s.store.GetVMMove(ctx, m.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && m.EndedAt != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	vm, err := s.vms.GetVirtualMachine(ctx, m.ProjectID, m.VMID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && vm.Status == domain.VirtualMachineDeleting {
		return nil // the move goes with it
	}
	if err != nil {
		return fmt.Errorf("read the vm: %w", err)
	}
	look, err := s.mover.LookAtRestart(ctx, m.VMID)
	if err != nil {
		return fmt.Errorf("look: %w", err)
	}
	step := m.NextRestart(look, s.now())
	record := func() error { return s.store.RecordVMMove(ctx, m.ID, step.VMMoveStep) }
	act := func() error {
		if step.Act == "" {
			return nil
		}
		if err := s.mover.Restart(ctx, m, step.Act); err != nil {
			return fmt.Errorf("%s: %w", step.Act, err)
		}
		return nil
	}
	first, then := record, act
	switch step.State {
	case domain.VMMoveDone, domain.VMMoveFailed, domain.VMMoveCanceled:
		first, then = act, record
	}
	if err := first(); err != nil {
		return err
	}
	return then()
}
