package httpapi

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type fakeMoves struct {
	mu    sync.Mutex // the loop and requests use it together
	move  domain.VMMove
	look  domain.VMMoveLook
	did   []string
	fails string
	// restart is what the cluster has of a VM moved by a restart.
	restart domain.VMRestartLook
	// failedDisk keeps the VM from starting again.
	failedDisk string
}

func (f *fakeMoves) do(what string) error {
	f.did = append(f.did, what)
	if f.fails == what {
		return errors.New(what + " failed")
	}
	return nil
}

func (f *fakeMoves) ListUnendedVMMoves(context.Context) ([]domain.VMMove, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.move.EndedAt != nil {
		return nil, nil
	}
	return []domain.VMMove{f.move}, nil
}

func (f *fakeMoves) StopVMMove(_ context.Context, _, reason string) (domain.VMMove, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.do("stop")
	if err == nil && f.move.Stopping == "" {
		f.move.Stopping = reason
	}
	return f.move, err
}

func (f *fakeMoves) RecordVMMove(_ context.Context, _ string, step domain.VMMoveStep) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.do("record " + step.State); err != nil {
		return err
	}
	f.move.State, f.move.Reason, f.move.ToHost, f.move.Detail = step.State, step.Reason, step.ToHost, step.Detail
	if f.move.Stopping == "" {
		f.move.Stopping = step.Stopping
	}
	switch step.State {
	case domain.VMMoveDone, domain.VMMoveFailed, domain.VMMoveCanceled:
		f.move.EndedAt = &time.Time{}
	}
	return nil
}

func (f *fakeMoves) Look(context.Context, domain.VMMove) (domain.VMMoveLook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.look, f.do("look")
}

func (f *fakeMoves) Ask(context.Context, domain.VMMove) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.do("ask")
	if err == nil {
		f.look.Asked = true
	}
	return err
}

func (f *fakeMoves) FailedDisk(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failedDisk, f.do("failed disk")
}

func (f *fakeMoves) LookAtRestart(context.Context, string) (domain.VMRestartLook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restart, f.do("look")
}

func (f *fakeMoves) Restart(_ context.Context, _ domain.VMMove, act string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.do(act)
}

func (f *fakeMoves) GetVMMove(context.Context, string) (domain.VMMove, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.move, nil
}

func (f *fakeMoves) UserStopsVM(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.do("user stops")
	if err == nil && f.move.Restarts && f.move.EndedAt == nil {
		f.move.Stopping = domain.VMMoveStopped
	}
	return err
}

func (f *fakeMoves) TakeBack(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.do("take back")
	if err == nil {
		f.look.Asked = false
	}
	return err
}

// moveSync is the loop over a fake's move, of a VM that is there.
func moveSync(f *fakeMoves) *VMMoveSync {
	vm := domain.VirtualMachine{ID: f.move.VMID, ProjectID: f.move.ProjectID, Status: "Running"}
	return NewVMMoveSync(&VMMoves{Store: f, Mover: f, locks: &vpcLocks{}}, &fakeCatalogStore{vms: []domain.VirtualMachine{vm}})
}

func newMove() *fakeMoves {
	return &fakeMoves{move: domain.VMMove{ID: "move-1", VMID: "platform-web", FromHost: "kvm1", State: domain.VMMoveWaiting, CreatedAt: time.Now()},
		look: domain.VMMoveLook{Running: true, Host: "kvm1", Movable: true}}
}

func TestVMMoveSyncCarriesAMoveThrough(t *testing.T) {
	f := newMove()
	s := moveSync(f)
	s.round(context.Background())
	s.round(context.Background())
	if want := []string{"look", "ask", "record Moving", "look"}; !slices.Equal(f.did, want) {
		t.Fatalf("did %v, want %v", f.did, want)
	}
	f.look.Succeeded, f.look.Host = true, "kvm2"
	s.round(context.Background())
	if f.move.State != domain.VMMoveDone || f.move.ToHost != "kvm2" {
		t.Fatalf("%+v", f.move)
	}
}

// An API that ends between asking the cluster and writing that down asks for the same move, not for another.
func TestVMMoveSyncGoesOnAfterARestart(t *testing.T) {
	f := newMove()
	f.fails = "record Moving"
	moveSync(f).round(context.Background())
	f.fails, f.did = "", nil
	moveSync(f).round(context.Background())
	if want := []string{"look", "record Moving"}; !slices.Equal(f.did, want) {
		t.Fatalf("did %v, want %v", f.did, want)
	}
}

func TestVMMoveSyncGivesUpWithoutRoom(t *testing.T) {
	f := newMove()
	s := moveSync(f)
	s.round(context.Background())
	f.did = nil
	f.look.NoRoomSince = time.Now().Add(-2 * domain.VMMoveNoRoomAfter)
	f.fails = "take back"
	s.round(context.Background())
	if want := []string{"look", "stop", "take back"}; !slices.Equal(f.did, want) || f.move.EndedAt != nil {
		t.Fatalf("did %v, want %v; %+v", f.did, want, f.move)
	}
	// Room there is after all does not undo it, and why it was given up is not forgotten.
	f.fails, f.look.NoRoomSince = "", time.Time{}
	s.round(context.Background())
	s.round(context.Background())
	if f.move.State != domain.VMMoveFailed || f.move.Reason != domain.VMMoveNoRoom {
		t.Fatalf("%+v", f.move)
	}
}

func TestVMMoveSyncSaysNothingOfAClusterThatDoesNotAnswer(t *testing.T) {
	f := newMove()
	f.move.State, f.fails = domain.VMMoveMoving, "look"
	moveSync(f).round(context.Background())
	if !slices.Equal(f.did, []string{"look"}) || f.move.EndedAt != nil {
		t.Fatalf("did %v; %+v", f.did, f.move)
	}
}

// Why the cluster refuses is written down once, and forgotten when it takes the move after all.
func TestVMMoveSyncKeepsWhyTheClusterRefuses(t *testing.T) {
	f := newMove()
	f.fails = "ask"
	moveSync(f).round(context.Background())
	moveSync(f).round(context.Background())
	if want := []string{"look", "ask", "record Waiting", "look", "ask"}; !slices.Equal(f.did, want) || f.move.Detail != "ask failed" || f.move.EndedAt != nil {
		t.Fatalf("did %v, want %v; %+v", f.did, want, f.move)
	}
	f.fails = ""
	moveSync(f).round(context.Background())
	if f.move.State != domain.VMMoveMoving || f.move.Detail != "" {
		t.Fatalf("%+v", f.move)
	}
}
