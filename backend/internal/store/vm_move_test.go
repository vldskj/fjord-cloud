package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestVMMoves(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	exec(t, db, `INSERT INTO virtual_machines (id, project_id, name, image_id, status, cpu, memory_bytes, root_disk_bytes)
VALUES ('platform-web', 'platform', 'web', 'platform-cirros', 'Running', 2, 100, 1000)`)
	vm, err := db.GetVirtualMachine(ctx, "platform", "platform-web")
	if err != nil {
		t.Fatal(err)
	}
	anew := vm
	anew.CreatedAt = vm.CreatedAt.Add(-time.Second)
	if _, err := db.StartVMMove(ctx, anew, "kvm1", "", false, "root"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a vm made anew: %v", err)
	}
	if moving, _, err := db.VMMoving(ctx, vm.ID); err != nil || moving {
		t.Errorf("moving %v %v", moving, err)
	}
	move, err := db.StartVMMove(ctx, vm, "kvm1", "kvm2", false, "root")
	if err != nil || move.State != domain.VMMoveWaiting || move.VMName != "web" || move.ProjectID != "platform" || move.ChosenHost != "kvm2" || move.EndedAt != nil {
		t.Fatalf("%+v %v", move, err)
	}
	if _, err := db.StartVMMove(ctx, vm, "kvm1", "", false, "root"); !errors.Is(err, ErrVMMoving) {
		t.Errorf("a second one: %v", err)
	}
	if moving, _, err := db.VMMoving(ctx, vm.ID); err != nil || !moving {
		t.Errorf("moving %v %v", moving, err)
	}

	if _, err := db.StopVMMoveOf(ctx, "platform-db", domain.VMMoveByAdmin); !errors.Is(err, ErrNotFound) {
		t.Errorf("stop the move of a vm that has none: %v", err)
	}
	for _, reason := range []string{domain.VMMoveNoRoom, domain.VMMoveByAdmin} {
		if m, err := db.StopVMMove(ctx, move.ID, reason); err != nil || m.Stopping != domain.VMMoveNoRoom {
			t.Errorf("stop for %s: %+v %v", reason, m, err)
		}
	}
	if err := db.RecordVMMove(ctx, move.ID, domain.VMMoveStep{State: domain.VMMoveMoving}); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListUnendedVMMoves(ctx); err != nil || len(list) != 1 || list[0].State != domain.VMMoveMoving || list[0].Stopping != domain.VMMoveNoRoom {
		t.Errorf("under way: %+v %v", list, err)
	}
	if err := db.RecordVMMove(ctx, move.ID, domain.VMMoveStep{State: domain.VMMoveFailed, Reason: domain.VMMoveNoRoom}); err != nil {
		t.Fatal(err)
	}
	// An end is final.
	if err := db.RecordVMMove(ctx, move.ID, domain.VMMoveStep{State: domain.VMMoveDone, ToHost: "kvm2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StopVMMove(ctx, move.ID, domain.VMMoveByAdmin); !errors.Is(err, ErrNotFound) {
		t.Errorf("stop an ended one: %v", err)
	}
	if list, err := db.ListUnendedVMMoves(ctx); err != nil || len(list) != 0 {
		t.Errorf("under way after the end: %+v %v", list, err)
	}

	next, err := db.StartVMMove(ctx, vm, "kvm1", "", false, "root")
	if err != nil {
		t.Fatalf("after the first one ended: %v", err)
	}
	list, err := db.ListVMMoves(ctx, time.Now().Add(-time.Hour))
	if err != nil || len(list) != 2 || list[0].ID != next.ID || list[1].State != domain.VMMoveFailed || list[1].EndedAt == nil {
		t.Errorf("list: %+v %v", list, err)
	}
	if list, err := db.ListVMMoves(ctx, time.Now().Add(time.Hour)); err != nil || len(list) != 1 || list[0].ID != next.ID {
		t.Errorf("those that ended long ago are left out: %+v %v", list, err)
	}

	exec(t, db, `UPDATE virtual_machines SET status = 'Deleting' WHERE id = 'platform-web'`)
	if m, err := db.StopVMMoveOf(ctx, vm.ID, domain.VMMoveByAdmin); err != nil || m.ID != next.ID || m.Stopping != domain.VMMoveByAdmin {
		t.Errorf("stop the move of a vm: %+v %v", m, err)
	}
	exec(t, db, `UPDATE vm_moves SET ended_at = now()`)
	if _, err := db.StartVMMove(ctx, vm, "kvm1", "", false, "root"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a vm being deleted: %v", err)
	}
	exec(t, db, `DELETE FROM virtual_machines WHERE id = 'platform-web'`)
	if list, err := db.ListVMMoves(ctx, time.Time{}); err != nil || len(list) != 0 {
		t.Errorf("after the vm is gone: %+v %v", list, err)
	}
}

func TestVMMovesByRestart(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	exec(t, db, `INSERT INTO virtual_machines (id, project_id, name, image_id, status, cpu, memory_bytes, root_disk_bytes)
VALUES ('platform-web', 'platform', 'web', 'platform-cirros', 'Running', 2, 100, 1000)`)
	vm, err := db.GetVirtualMachine(ctx, "platform", "platform-web")
	if err != nil {
		t.Fatal(err)
	}
	live, err := db.StartVMMove(ctx, vm, "kvm1", "", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UserStopsVM(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if m, err := db.GetVMMove(ctx, live.ID); err != nil || m.Stopping != "" || m.Restarts {
		t.Errorf("a move of a running vm: %+v %v", m, err)
	}
	exec(t, db, `UPDATE vm_moves SET ended_at = now()`)
	if moving, restarts, err := db.VMMoving(ctx, vm.ID); moving || restarts || err != nil {
		t.Errorf("ended: %v %v %v", moving, restarts, err)
	}

	move, err := db.StartVMMove(ctx, vm, "kvm1", "", true, "root")
	if err != nil || !move.Restarts || move.MemoryBytes != 100 {
		t.Fatalf("%+v %v", move, err)
	}
	if moving, restarts, err := db.VMMoving(ctx, vm.ID); !moving || !restarts || err != nil {
		t.Errorf("under way: %v %v %v", moving, restarts, err)
	}
	record := func(step domain.VMMoveStep) domain.VMMove {
		t.Helper()
		exec(t, db, `UPDATE vm_moves SET step_at = now() - interval '1 hour', seen_at = now() - interval '1 hour' WHERE ended_at IS NULL`)
		if err := db.RecordVMMove(ctx, move.ID, step); err != nil {
			t.Fatal(err)
		}
		m, err := db.GetVMMove(ctx, move.ID)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	fresh := func(at time.Time) bool { return time.Since(at).Abs() < time.Minute }
	if m := record(domain.VMMoveStep{State: domain.VMMoveStarting}); !fresh(m.StepAt) || !fresh(m.SeenAt) {
		t.Errorf("a new state: %+v", m)
	}
	if m := record(domain.VMMoveStep{State: domain.VMMoveStarting}); fresh(m.StepAt) || !fresh(m.SeenAt) {
		t.Errorf("the same state: %+v", m)
	}
	record(domain.VMMoveStep{State: domain.VMMoveReturning, Stopping: domain.VMMoveNotStartedThere})
	if m := record(domain.VMMoveStep{State: domain.VMMoveReturning, Stopping: domain.VMMoveByAdmin}); m.Stopping != domain.VMMoveNotStartedThere {
		t.Errorf("the first reason stays: %+v", m)
	}
	// But for that of the user, who wants the vm off.
	if err := db.UserStopsVM(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if m := record(domain.VMMoveStep{State: domain.VMMoveReturning}); m.Stopping != domain.VMMoveStopped {
		t.Errorf("the user's: %+v", m)
	}
}
