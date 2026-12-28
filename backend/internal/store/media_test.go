package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// An ISO put in a VM's drive is recorded with a new copy number before the copy is made, and each change takes the
// next number, so a copy being deleted never shares a name with the one being made.
func TestInsertMediaRecordsANewCopyEachTime(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	a := registerReadyISO(t, db, ctx, "ma-"+sfx)
	b := registerReadyISO(t, db, ctx, "mb-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "media-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })

	first, err := db.InsertMedia(ctx, "platform", vm.ID, a.ID)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if first.Generation != 1 || first.Image.ID != a.ID || first.Before.MediaImageID != "" {
		t.Fatalf("first insert %+v", first)
	}
	got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != a.ID || got.MediaGeneration != 1 || got.MediaNewest != 1 {
		t.Fatalf("after insert %+v", got)
	}
	second, err := db.InsertMedia(ctx, "platform", vm.ID, b.ID)
	if err != nil || second.Generation != 2 || second.Before.MediaImageID != a.ID || second.Before.MediaGeneration != 1 {
		t.Fatalf("swap %+v %v", second, err)
	}
	// A swap whose copy could not be made puts the ISO before back; its number stays used.
	if err := db.UndoMediaInsert(ctx, "platform", vm.ID, second, false); err != nil {
		t.Fatal(err)
	}
	got, _ = db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != a.ID || got.MediaGeneration != 1 || got.MediaNewest != 2 {
		t.Fatalf("after undo %+v", got)
	}
	if err := db.EjectMedia(ctx, "platform", vm.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != "" || got.MediaNewest != 2 {
		t.Fatalf("after eject %+v", got)
	}
	third, err := db.InsertMedia(ctx, "platform", vm.ID, a.ID)
	if err != nil || third.Generation != 3 {
		t.Fatalf("insert after eject %+v %v", third, err)
	}
}

// An undo that comes after another change leaves that change alone.
func TestUndoMediaInsertLeavesALaterChange(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	a := registerReadyISO(t, db, ctx, "ua-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "undo-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	first, err := db.InsertMedia(ctx, "platform", vm.ID, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.UndoMediaInsert(ctx, "platform", vm.ID, first, false); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != a.ID || got.MediaGeneration != 2 {
		t.Fatalf("a later insert was undone: %+v", got)
	}
}

// Only a ready ISO the project may use goes in; a disk image, one not ready and another project's are refused.
func TestInsertMediaTakesOnlyAReadyISO(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "only-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, "platform-cirros"); !errors.Is(err, ErrImageNotISO) {
		t.Fatalf("disk image: %v", err)
	}
	size := int64(64 << 20)
	pending, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "pend-" + sfx, OSType: "linux",
		SourceURL: "https://example.com/p.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, pending.ID); !errors.Is(err, ErrImageNotReady) {
		t.Fatalf("iso not ready: %v", err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, "no-such-image"); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("missing image: %v", err)
	}
	// Another project's ISO, ready, is not this project's to use.
	other, err := db.CreateImage(ctx, "data", domain.CreateImageInput{Name: "other-" + sfx, OSType: "linux",
		SourceURL: "https://example.com/o.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteImage(context.Background(), "data", other.ID, time.Time{}, nil) })
	if ok, err := db.SetImageCacheState(ctx, other.ID, other.CacheStatus, domain.ImageCacheState{CacheVolume: domain.ImageCacheVolumeName(other.ID),
		CacheStatus: domain.ImageCacheReady, Status: "Ready"}); err != nil || !ok {
		t.Fatalf("cache ready: %v %v", ok, err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, other.ID); !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("another project's iso: %v", err)
	}
	if _, err := db.InsertMedia(ctx, "platform", "no-such-vm", pending.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing vm: %v", err)
	}
	got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != "" || got.MediaNewest != 0 {
		t.Fatalf("a refused insert was recorded: %+v", got)
	}
}

// An ISO in a VM's drive is not deleted, and its copy counts as disk until it is taken out.
func TestMediaHoldsItsImageAndCountsAsDisk(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "hold-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "hold-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	before, err := db.GetProjectUsage(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteImage(ctx, "platform", iso.ID, time.Time{}, nil); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("delete an iso in a drive: %v", err)
	}
	after, _ := db.GetProjectUsage(ctx, "platform")
	if grew := after.Usage[domain.QuotaDiskBytes] - before.Usage[domain.QuotaDiskBytes]; grew != domain.ImageCacheBytes(*iso.MinRootDiskBytes) {
		t.Fatalf("disk grew by %d, want %d", grew, domain.ImageCacheBytes(*iso.MinRootDiskBytes))
	}
	if err := db.EjectMedia(ctx, "platform", vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteImage(ctx, "platform", iso.ID, time.Time{}, nil); err != nil {
		t.Fatalf("delete after eject: %v", err)
	}
}

// Putting an ISO in counts against the project's disk limit.
func TestInsertMediaKeepsToTheDiskQuota(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "mq-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "mq-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	usage, err := db.GetProjectUsage(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateProject(ctx, "platform", nil, nil, domain.ProjectAmounts{domain.QuotaDiskBytes: usage.Usage[domain.QuotaDiskBytes]}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.UpdateProject(context.Background(), "platform", nil, nil, domain.ProjectAmounts{}) })
	var over *QuotaError
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID); !errors.As(err, &over) {
		t.Fatalf("expected the quota to refuse, got %v", err)
	}
}

// An ISO is copied once for each CD-ROM it is in, also when the same ISO is in more than one of a VM's.
func TestEveryCDCopyCountsAsDisk(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "each-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "each-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	copyBytes := domain.ImageCacheBytes(*iso.MinRootDiskBytes)
	before, err := db.GetProjectUsage(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET image_id = $2, install_iso_attached = true, driver_iso_image_id = $2 WHERE id = $1`,
		vm.ID, iso.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := db.GetProjectUsage(ctx, "platform")
	if grew := after.Usage[domain.QuotaDiskBytes] - before.Usage[domain.QuotaDiskBytes]; grew != 3*copyBytes {
		t.Fatalf("disk grew by %d, want 3 copies of %d", grew, copyBytes)
	}
}

// A disk found in the way of a new copy is left: its number is kept apart, so it is never taken for an old copy.
func TestADiskInTheWayIsLeftApart(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "way-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "way-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	first, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UndoMediaInsert(ctx, "platform", vm.ID, first, true); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.MediaImageID != "" || got.MediaNewest != 1 || len(got.MediaLeft) != 1 || got.MediaLeft[0] != 1 {
		t.Fatalf("after a disk in the way %+v", got)
	}
	second, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID)
	if err != nil || second.Generation != 2 {
		t.Fatalf("next insert %+v %v", second, err)
	}
	if err := db.UndoMediaInsert(ctx, "platform", vm.ID, second, false); err != nil {
		t.Fatal(err)
	}
	if got, _ = db.GetVirtualMachine(ctx, "platform", vm.ID); len(got.MediaLeft) != 1 {
		t.Fatalf("a copy that failed is not left apart: %+v", got)
	}
}

// Once no copy is left in the cluster, that is recorded, unless a copy was made since it was read.
func TestMediaClearedOnlyForWhatWasRead(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "clr-"+sfx)
	vm := createTestVM(t, db, ctx, "platform", "clr-"+sfx)
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	for range 2 {
		if _, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID); err != nil {
			t.Fatal(err)
		}
	}
	read, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	// With copy 2 in the drive, no more than copy 1 is recorded cleared: copy 2 is still there.
	if err := db.MarkMediaCleared(ctx, read); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID); got.MediaCleared != 1 {
		t.Fatalf("cleared with copy 2 in the drive: %+v", got)
	}
	exec(t, db, `UPDATE virtual_machines SET media_cleared = 0 WHERE id = '`+vm.ID+`'`)
	older := read
	older.MediaNewest, older.MediaGeneration = 1, 1
	if err := db.MarkMediaCleared(ctx, older); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID); got.MediaCleared != 0 {
		t.Fatalf("cleared after a newer copy: %+v", got)
	}
	// Taken out since it was read: the copy that was in the drive is still there.
	if err := db.EjectMedia(ctx, "platform", vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkMediaCleared(ctx, read); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID); got.MediaCleared != 0 {
		t.Fatalf("cleared after an eject: %+v", got)
	}
	read, _ = db.GetVirtualMachine(ctx, "platform", vm.ID)
	if err := db.MarkMediaCleared(ctx, read); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID); got.MediaCleared != 2 {
		t.Fatalf("not cleared: %+v", got)
	}
}

// The VMs whose drive may have copies are listed for the sweep: one with an ISO in, or whose old copies are not all
// known gone; not one with nothing, nor one being deleted, whose delete takes its copies.
func TestListVMsWithMediaCopies(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "lc-"+sfx)
	plain := createTestVM(t, db, ctx, "platform", "lc-plain-"+sfx)
	used := createTestVM(t, db, ctx, "platform", "lc-used-"+sfx)
	gone := createTestVM(t, db, ctx, "platform", "lc-gone-"+sfx)
	// in: one ISO in, nothing before it; swapped: the second in, the first to clear; beside: one in and a failed insert
	// numbered past it.
	in := createTestVM(t, db, ctx, "platform", "lc-in-"+sfx)
	swapped := createTestVM(t, db, ctx, "platform", "lc-swapped-"+sfx)
	beside := createTestVM(t, db, ctx, "platform", "lc-beside-"+sfx)
	for _, vm := range []domain.VirtualMachine{plain, used, gone, in, swapped, beside} {
		t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", vm.ID) })
	}
	for _, vm := range []domain.VirtualMachine{used, gone, in, swapped, swapped, beside} {
		if _, err := db.InsertMedia(ctx, "platform", vm.ID, iso.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET media_newest = media_generation + 1 WHERE id = $1`, beside.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.EjectMedia(ctx, "platform", used.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", gone.ID, nil); err != nil {
		t.Fatal(err)
	}
	vms, err := db.ListVMsWithMediaCopies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, vm := range vms {
		listed[vm.ID] = true
	}
	if !listed[used.ID] || !listed[swapped.ID] || !listed[beside.ID] || listed[plain.ID] || listed[gone.ID] || listed[in.ID] {
		t.Fatalf("listed %v", listed)
	}
}
