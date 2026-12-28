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
	if _, err := db.StartVMMove(ctx, anew, "kvm1", "", "root"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a vm made anew: %v", err)
	}
	if moving, err := db.VMMoving(ctx, vm.ID); err != nil || moving {
		t.Errorf("moving %v %v", moving, err)
	}
	move, err := db.StartVMMove(ctx, vm, "kvm1", "kvm2", "root")
	if err != nil || move.State != domain.VMMoveWaiting || move.VMName != "web" || move.ProjectID != "platform" || move.ChosenHost != "kvm2" || move.EndedAt != nil {
		t.Fatalf("%+v %v", move, err)
	}
	if _, err := db.StartVMMove(ctx, vm, "kvm1", "", "root"); !errors.Is(err, ErrVMMoving) {
		t.Errorf("a second one: %v", err)
	}
	if moving, err := db.VMMoving(ctx, vm.ID); err != nil || !moving {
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

	next, err := db.StartVMMove(ctx, vm, "kvm1", "", "root")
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
	if _, err := db.StartVMMove(ctx, vm, "kvm1", "", "root"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a vm being deleted: %v", err)
	}
	exec(t, db, `DELETE FROM virtual_machines WHERE id = 'platform-web'`)
	if list, err := db.ListVMMoves(ctx, time.Time{}); err != nil || len(list) != 0 {
		t.Errorf("after the vm is gone: %+v %v", list, err)
	}
}
