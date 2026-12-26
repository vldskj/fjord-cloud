package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A volume grows only to a larger size within the limits of a volume, and only while it is not being reverted.
func TestGrowVolumeOnlyGrows(t *testing.T) {
	db, ctx, suffix := openVolumeTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "grow-"+suffix)
	for size, want := range map[int64]error{0: ErrVolumeNotLarger, 1 << 30: ErrVolumeNotLarger, 1025 << 30: ErrVolumeSizeOutOfRange} {
		if _, err := db.GrowVolume(ctx, "platform", v.ID, size); !errors.Is(err, want) {
			t.Errorf("to %d: %v, want %v", size, err, want)
		}
	}
	grown, err := db.GrowVolume(ctx, "platform", v.ID, 5<<30)
	if err != nil || grown.SizeBytes != 5<<30 {
		t.Fatalf("grow: %+v %v", grown, err)
	}
	if got, _ := db.GetVolume(ctx, "platform", v.ID); got.SizeBytes != 5<<30 {
		t.Fatalf("stored %d", got.SizeBytes)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE volumes SET reverting_to = 's' WHERE id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowVolume(ctx, "platform", v.ID, 6<<30); !errors.Is(err, ErrVolumeReverting) {
		t.Fatalf("while reverting: %v", err)
	}
	if _, err := db.GrowVolume(ctx, "other", v.ID, 6<<30); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("other project: %v", err)
	}
	all, err := db.ListAllVolumes(ctx)
	if err != nil || !slices.ContainsFunc(all, func(x domain.Volume) bool { return x.ID == v.ID && x.SizeBytes == 5<<30 }) {
		t.Fatalf("all volumes: %v", err)
	}
}

// What a volume grows by counts against its project's disk limit, checked in the same transaction.
func TestGrowVolumeIsWithinTheQuota(t *testing.T) {
	db, _, _ := quotaDB(t)
	ctx := context.Background()
	setQuota(t, db, limits{"diskBytes": 10 << 30})
	v, err := db.CreateVolume(ctx, "web", domain.CreateVolumeInput{Name: "data", SizeGiB: 4})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.GrowVolume(ctx, "web", v.ID, 11<<30)
	wantExcess(t, "grow", err, domain.QuotaExcess{Resource: "diskBytes", Requested: 7 << 30, Used: 4 << 30, Limit: 10 << 30})
	if got, _ := db.GetVolume(ctx, "web", v.ID); got.SizeBytes != 4<<30 {
		t.Fatalf("grew past the limit: %d", got.SizeBytes)
	}
	if _, err := db.GrowVolume(ctx, "web", v.ID, 10<<30); err != nil {
		t.Fatal(err)
	}
}

// A VM's root disk grows only to a larger size, within the project's disk limit, and not while the VM is being
// deleted or its root disk reverted.
func TestGrowRootDisk(t *testing.T) {
	db, _, machineType := quotaDB(t)
	ctx := context.Background()
	setQuota(t, db, limits{"diskBytes": 30 << 30})
	plan, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: "a", ImageID: "platform-cirros", MachineTypeID: machineType})
	if err != nil {
		t.Fatal(err)
	}
	id := plan.VirtualMachine.ID
	for size, want := range map[int64]error{20 << 30: ErrVolumeNotLarger, 1025 << 30: ErrRootDiskTooLarge} {
		if _, err := db.GrowRootDisk(ctx, "web", id, size); !errors.Is(err, want) {
			t.Errorf("to %d: %v, want %v", size, err, want)
		}
	}
	_, err = db.GrowRootDisk(ctx, "web", id, 31<<30)
	wantExcess(t, "past the limit", err, domain.QuotaExcess{Resource: "diskBytes", Requested: 11 << 30, Used: 20 << 30, Limit: 30 << 30})
	vm, err := db.GrowRootDisk(ctx, "web", id, 30<<30)
	if err != nil || vm.RootDiskBytes != 30<<30 {
		t.Fatalf("grow: %+v %v", vm, err)
	}
	all, err := db.ListAllVirtualMachines(ctx)
	if err != nil || !slices.ContainsFunc(all, func(x domain.VirtualMachine) bool { return x.ID == id && x.RootDiskBytes == 30<<30 }) {
		t.Fatalf("all VMs: %v", err)
	}
	setQuota(t, db, limits{"diskBytes": 100 << 30})
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET reverting_to = 's' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowRootDisk(ctx, "web", id, 40<<30); !errors.Is(err, ErrVMReverting) {
		t.Fatalf("while reverting: %v", err)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET reverting_to = NULL, status = $2 WHERE id = $1`, id, domain.VirtualMachineDeleting); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowRootDisk(ctx, "web", id, 40<<30); !errors.Is(err, ErrVMDeleting) {
		t.Fatalf("while deleting: %v", err)
	}
	if _, err := db.GrowRootDisk(ctx, "web", "web-none", 40<<30); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no VM: %v", err)
	}
}
