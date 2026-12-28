package store

import (
	"context"
	"errors"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A VM being deleted keeps its row until the cluster has let it go: it still counts in its project's usage, and
// its project is not empty.
func TestDeletingVirtualMachineStaysCounted(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	if _, err := db.CreateProject(ctx, "web", "Web", ""); err != nil {
		t.Fatal(err)
	}
	vm := createTestVM(t, db, ctx, "web", "gone")
	if err := db.MarkVirtualMachineDeleting(ctx, "web", vm.ID, nil); err != nil {
		t.Fatalf("mark deleting: %v", err)
	}
	got, err := db.GetVirtualMachine(ctx, "web", vm.ID)
	if err != nil || got.Status != domain.VirtualMachineDeleting {
		t.Fatalf("get: %+v %v", got.Status, err)
	}
	deleting, err := db.ListDeletingVirtualMachines(ctx)
	if err != nil || len(deleting) != 1 || deleting[0].ID != vm.ID {
		t.Fatalf("deleting: %+v %v", deleting, err)
	}
	summary, err := db.GetProjectSummary(ctx, "web")
	if err != nil || summary.Contents.VMs != 1 || summary.CPUMillis != int64(vm.CPU)*1000 || summary.MemoryBytes != vm.MemoryBytes {
		t.Fatalf("usage: %+v %v", summary, err)
	}
	v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: "data", SizeGiB: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AttachVolume(ctx, "web", v.ID, vm.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attach to a deleting VM: %v", err)
	}
	if err := db.DeleteVolume(ctx, "web", v.ID, func(domain.Volume) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if left, err := db.DeleteProject(ctx, "web", inNoCluster); !errors.Is(err, ErrProjectInUse) || left.VMs != 1 {
		t.Fatalf("delete project: %+v %v", left, err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "web", vm.ID, nil); err != nil {
		t.Fatalf("mark again: %v", err)
	}
	if err := db.DeleteVirtualMachine(ctx, "web", vm.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetVirtualMachine(ctx, "web", vm.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get a gone VM: %v", err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "web", vm.ID, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mark a gone VM: %v", err)
	}
	if deleting, _ := db.ListDeletingVirtualMachines(ctx); len(deleting) != 0 {
		t.Fatalf("still deleting: %+v", deleting)
	}
}
