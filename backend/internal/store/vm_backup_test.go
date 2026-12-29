package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// A backup of a VM takes its root disk and every attached volume, in that order, as they are when it is asked for.
func TestVMBackupTakesItsDisks(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "vbd-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "vbdv-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateVMBackup(ctx, "platform", "vbdb-"+sfx, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if b.Kind != domain.BackupKindVM || b.SourceID != vm.ID || b.SourceName != vm.Name || b.Status != domain.BackupQueued {
		t.Fatalf("backup %+v", b)
	}
	want := []domain.BackupPart{
		{Kind: domain.BackupPartRootDisk, Name: vm.Name, SizeBytes: vm.RootDiskBytes, DiskGeneration: vm.RootDiskGeneration},
		{Kind: domain.BackupPartVolume, VolumeID: v.ID, Name: v.Name, SizeBytes: v.SizeBytes, DiskGeneration: v.DiskGeneration},
	}
	if len(b.Parts) != 2 || b.Parts[0] != want[0] || b.Parts[1] != want[1] {
		t.Fatalf("parts %+v, want %+v", b.Parts, want)
	}
	if b.SizeBytes != vm.RootDiskBytes+v.SizeBytes {
		t.Fatalf("size %d", b.SizeBytes)
	}
	if b.VM == nil || b.VM.MachineTypeID != vm.MachineTypeID || b.VM.CPU != vm.CPU || b.VM.MemoryBytes != vm.MemoryBytes ||
		b.VM.ImageID != vm.ImageID || b.VM.Firmware != vm.Firmware || b.VM.OSType != vm.OSType {
		t.Fatalf("settings %+v of %+v", b.VM, vm)
	}
	got, err := db.GetBackup(ctx, "platform", b.ID)
	if err != nil || len(got.Parts) != 2 || got.Parts[1] != want[1] || got.VM == nil || *got.VM != *b.VM {
		t.Fatalf("read back %+v %v", got, err)
	}
	// A volume backup has no parts of its own to tell: it is its one disk.
	other := createTestVolume(t, db, ctx, "platform", "vbdo-"+sfx)
	if vb := mustBackup(t, db, "platform", "vbdob-"+sfx, other); len(vb.Parts) != 0 || vb.VM != nil {
		t.Fatalf("volume backup %+v", vb)
	}
}

// From the time it is asked for until it is copied or cancelled, a VM's backup keeps the VM and its volumes as they
// are; the error names the backup.
func TestVMLockedWhileBackedUp(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "vbl-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "vblv-"+sfx)
	more := createTestVolume(t, db, ctx, "platform", "vblm-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	name := "vblb-" + sfx
	b, err := db.CreateVMBackup(ctx, "platform", name, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateVMBackup(ctx, "platform", "vblb2-"+sfx, vm.ID, "admin"); !errors.Is(err, ErrBackupInProgress) {
		t.Fatalf("second backup: %v", err)
	}
	locked := func(when string) {
		t.Helper()
		if err := db.CheckVMFree(ctx, "platform", vm.ID); !errors.Is(err, ErrBackupInProgress) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: check: %v", when, err)
		}
		if err := db.AttachVolume(ctx, "platform", more.ID, vm.ID); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: attach: %v", when, err)
		}
		if err := db.DetachVolume(ctx, "platform", v.ID); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: detach: %v", when, err)
		}
		if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: delete: %v", when, err)
		}
		if _, err := db.CreateRootDiskSnapshot(ctx, "platform", "vbls-"+sfx, mustVM(t, db, vm.ID)); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: root snapshot: %v", when, err)
		}
		if _, err := db.StartVMRevert(ctx, "platform", vm.ID, "any", func(domain.VirtualMachine) error { return nil }); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: revert: %v", when, err)
		}
		if err := db.CheckVolumeFree(ctx, "platform", v.ID); !errors.Is(err, ErrBackupInProgress) {
			t.Errorf("%s: its volume: %v", when, err)
		}
		if err := db.CheckVolumeFree(ctx, "platform", more.ID); err != nil {
			t.Errorf("%s: another volume: %v", when, err)
		}
	}
	locked("queued")
	w, ok, err := db.NextBackupWork(ctx)
	if err != nil || !ok || w.Backup.ID != b.ID {
		t.Fatalf("next: %+v %v %v", w, ok, err)
	}
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	locked("running")
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	locked("cancelling")
	if err := db.FinishBackup(ctx, b.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckVMFree(ctx, "platform", vm.ID); err != nil {
		t.Fatalf("free after cancel: %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", more.ID, vm.ID); err != nil {
		t.Fatalf("attach after cancel: %v", err)
	}

	// A backup still waiting goes at once when cancelled, and frees the VM.
	waiting, err := db.CreateVMBackup(ctx, "platform", "vblw-"+sfx, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MarkBackupDeleting(ctx, "platform", waiting.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckVMFree(ctx, "platform", vm.ID); err != nil {
		t.Fatalf("free after a waiting backup was cancelled: %v", err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); err != nil {
		t.Fatalf("delete once free: %v", err)
	}
}

// A VM that is reverting or being deleted, or has a volume that cannot be read as it is, is not backed up.
func TestVMBackupRefusesAChangingVM(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	reverting := createTestVM(t, db, ctx, "platform", "vbr-"+sfx)
	if _, err := db.StartVMRevert(ctx, "platform", reverting.ID, "any", func(domain.VirtualMachine) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateVMBackup(ctx, "platform", "vbrb-"+sfx, reverting.ID, "admin"); !errors.Is(err, ErrVMReverting) {
		t.Fatalf("reverting: %v", err)
	}
	deleting := createTestVM(t, db, ctx, "platform", "vbx-"+sfx)
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", deleting.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateVMBackup(ctx, "platform", "vbxb-"+sfx, deleting.ID, "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting: %v", err)
	}
	vm := createTestVM(t, db, ctx, "platform", "vbv-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "vbvv-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE volumes SET reverting_to = 'any' WHERE id = '`+v.ID+`'`)
	if _, err := db.CreateVMBackup(ctx, "platform", "vbvb-"+sfx, vm.ID, "admin"); !errors.Is(err, ErrVolumeReverting) {
		t.Fatalf("a volume reverting: %v", err)
	}
	if _, err := db.CreateVMBackup(ctx, "platform", "vbvb-"+sfx, "platform-nope-"+sfx, "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such VM: %v", err)
	}
}

func mustVM(t *testing.T, db *Postgres, id string) domain.VirtualMachine {
	t.Helper()
	vm, err := db.GetVirtualMachine(t.Context(), "platform", id)
	if err != nil {
		t.Fatal(err)
	}
	return vm
}
