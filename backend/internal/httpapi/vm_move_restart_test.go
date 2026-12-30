package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func newRestartMove(state string) *fakeMoves {
	f := newMove()
	f.move.Restarts, f.move.State, f.move.SeenAt, f.move.StepAt = true, state, time.Now(), time.Now()
	f.restart = domain.VMRestartLook{Exists: true, Instance: true, Running: true, Host: "kvm1"}
	return f
}

// It is written down that the move turns the VM off before it does, and that it ended only once nothing ties the VM.
func TestMoveByRestartIsWrittenDownInOrder(t *testing.T) {
	f := newRestartMove(domain.VMMoveWaiting)
	s := moveSync(f)
	s.round(context.Background())
	f.restart = domain.VMRestartLook{Exists: true, Halted: true, ByMove: true, Since: true}
	s.round(context.Background())
	f.restart = domain.VMRestartLook{Exists: true, Instance: true, Running: true, Host: "kvm2", Tied: true}
	s.round(context.Background())
	want := []string{"look", "record Stopping", "halt", "look", "record Starting", "start there", "look", "free", "record Done"}
	if !slices.Equal(f.did, want) || f.move.ToHost != "kvm2" {
		t.Errorf("did %v, want %v; %+v", f.did, want, f.move)
	}
}

func TestMoveByRestartDoesNothingItCannotWriteDown(t *testing.T) {
	f := newRestartMove(domain.VMMoveWaiting)
	f.fails = "record Stopping"
	moveSync(f).round(context.Background())
	if want := []string{"look", "record Stopping"}; !slices.Equal(f.did, want) {
		t.Errorf("did %v, want %v", f.did, want)
	}
	f = newRestartMove(domain.VMMoveStarting)
	f.restart.Host, f.restart.Tied, f.fails = "kvm2", true, "free"
	moveSync(f).round(context.Background())
	if want := []string{"look", "free"}; !slices.Equal(f.did, want) || f.move.EndedAt != nil {
		t.Errorf("did %v, want %v; %+v", f.did, want, f.move)
	}
}

func TestMoveByRestartKeepsOffOtherChanges(t *testing.T) {
	old := briefWait
	briefWait = 20 * time.Millisecond
	t.Cleanup(func() { briefWait = old })
	f := newRestartMove(domain.VMMoveStarting)
	s := moveSync(f)
	unlock, err := s.locks.lock(t.Context(), vmLock(f.move.ProjectID, f.move.VMID))
	if err != nil {
		t.Fatal(err)
	}
	s.round(context.Background())
	unlock()
	// One being deleted is not started again.
	s.vms.(*fakeCatalogStore).vms[0].Status = domain.VirtualMachineDeleting
	s.round(context.Background())
	s.vms.(*fakeCatalogStore).vms = nil
	s.round(context.Background())
	if len(f.did) != 0 {
		t.Errorf("did %v", f.did)
	}
}

func TestMoveByRestartIsAskedFor(t *testing.T) {
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.look.Movable = false
	f.want(f.send("root", "POST", movePath, `{}`), http.StatusConflict, "VM_NOT_MOVABLE")
	if w := f.send("root", "POST", movePath, `{"restart":true,"host":"kvm2"}`); w.Code != http.StatusAccepted || !f.moves.move.Restarts {
		t.Errorf("%d %s, %+v", w.Code, w.Body, f.moves.move)
	}
}

func TestUserRequestsDuringAMoveByRestart(t *testing.T) {
	const vm = "/api/v1/projects/mine/vms/mine-web"
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.move = domain.VMMove{ID: "move-1", VMID: "mine-web", State: domain.VMMoveStarting}
	// A move of a running VM is in the way of none of these.
	for _, action := range []string{"/start", "/restart"} {
		if w := f.send("root", "POST", vm+action, ""); w.Code != http.StatusAccepted {
			t.Errorf("%s: %d %s", action, w.Code, w.Body)
		}
	}
	moving := func() [2]any {
		var detail struct{ Data map[string]any }
		if err := json.Unmarshal(f.send("root", "GET", vm, "").Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		return [2]any{detail.Data["moving"], detail.Data["movingRunning"]}
	}
	if got := moving(); got != [2]any{nil, true} {
		t.Errorf("a move of a running VM is told as %v", got)
	}
	ended := time.Now()
	f.moves.move.EndedAt = &ended
	if got := moving(); got != [2]any{nil, nil} {
		t.Errorf("a move that has ended is told as %v", got)
	}
	f.moves.move.EndedAt, f.moves.move.Restarts = nil, true
	if got := moving(); got != [2]any{true, nil} {
		t.Errorf("a move by a restart is told as %v", got)
	}
	f.want(f.send("root", "POST", vm+"/start", ""), http.StatusConflict, "VM_MOVING")
	f.want(f.send("root", "POST", vm+"/restart", ""), http.StatusConflict, "VM_MOVING")
	for _, action := range []string{"/stop", "/force-stop"} {
		f.moves.move.Stopping = domain.VMMoveNoRoom
		if w := f.send("root", "POST", vm+action, ""); w.Code != http.StatusAccepted || f.moves.move.Stopping != domain.VMMoveStopped {
			t.Errorf("%s: %d %s, %+v", action, w.Code, w.Body, f.moves.move)
		}
	}
	// The VM is not turned off by its user when the move would turn it on again.
	stopped := len(f.provisioner.stoppedVMs)
	f.moves.fails = "user stops"
	f.want(f.send("root", "POST", vm+"/stop", ""), http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE")
	if len(f.provisioner.stoppedVMs) != stopped {
		t.Error("stopped all the same")
	}
}

// What needs a stopped VM is refused while a move has it off, wherever that is asked.
func TestAVMOffForAMoveIsNotHalted(t *testing.T) {
	f := newRestartMove(domain.VMMoveStarting)
	reader := movesAware{haltedReader{}, &VMMoves{Store: f, Mover: f}}
	if halted, err := reader.VirtualMachineHalted(t.Context(), "platform-web"); halted || !errors.Is(err, errVMRestartsToMove) {
		t.Errorf("%v %v", halted, err)
	}
	f.move.Restarts = false
	if halted, err := reader.VirtualMachineHalted(t.Context(), "platform-web"); !halted || err != nil {
		t.Errorf("without: %v %v", halted, err)
	}
	f.fails = "moving"
	if halted, err := reader.VirtualMachineHalted(t.Context(), "platform-web"); halted || err == nil {
		t.Errorf("not known: %v %v", halted, err)
	}
}

type haltedReader struct{ SnapshotStateReader }

func (haltedReader) VirtualMachineHalted(context.Context, string) (bool, error) { return true, nil }

// Several VMs checked together are not all turned off for room that one of them takes.
func TestKeepRoomForVMsOnTheirWay(t *testing.T) {
	hosts := []domain.Host{moveHost("kvm1", "", 9<<30), moveHost("kvm2", "", 5<<30), moveHost("kvm3", "", 4<<30), {Name: "unread"}}
	move := func(state, chosen string, restarts bool) domain.VMMove {
		return domain.VMMove{FromHost: "kvm1", ChosenHost: chosen, State: state, Restarts: restarts, MemoryBytes: 2 << 30}
	}
	free := func(moves ...domain.VMMove) (got [3]int64) {
		for i, h := range keepRoom(hosts, moves)[:3] {
			got[i] = h.FreeMemory() >> 30
		}
		return got
	}
	for name, c := range map[string]struct {
		got, want [3]int64
	}{
		"none":                           {free(), [3]int64{9, 5, 4}},
		"any, one by one":                {free(move(domain.VMMoveWaiting, "", true), move(domain.VMMoveStopping, "", true)), [3]int64{9, 3, 2}},
		"chosen":                         {free(move(domain.VMMoveStopping, "kvm3", true)), [3]int64{9, 5, 2}},
		"counted by the cluster already": {free(move(domain.VMMoveStarting, "kvm3", true), move(domain.VMMoveWaiting, "kvm3", false)), [3]int64{9, 5, 4}},
	} {
		if c.got != c.want {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	if hosts[1].FreeMemory() != 5<<30 {
		t.Error("the hosts themselves changed")
	}
}

// A VM that is on again and does not run, as one of its disks could not be made, is not kept from having that disk taken off.
func TestADiskComesOffOnceTheMoveGivesUp(t *testing.T) {
	const detach = "/api/v1/projects/mine/volumes/mine-v/detach"
	f := newMoveFixture(t, "Running")
	f.moves.move = domain.VMMove{ID: "move-1", VMID: "mine-web", ProjectID: "mine", FromHost: "kvm1", Restarts: true,
		State: domain.VMMoveReturning, Stopping: domain.VMMoveNotStartedThere, StepAt: time.Now(), SeenAt: time.Now()}
	f.moves.restart = domain.VMRestartLook{Exists: true, Instance: true}
	s := moveSync(f.moves)
	s.round(context.Background())
	f.want(f.send("root", "POST", detach, ""), http.StatusConflict, "VM_MOVING")
	f.moves.move.StepAt = time.Now().Add(-domain.VMMoveStartWithin)
	s.round(context.Background())
	if f.moves.move.State != domain.VMMoveFailed || f.moves.move.Reason != domain.VMMoveNotOnAgain {
		t.Fatalf("%+v", f.moves.move)
	}
	if w := f.send("root", "POST", detach, ""); w.Code != http.StatusNoContent {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
