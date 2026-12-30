package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// readyVMBackup backs up a VM with one volume, and has the line finish the copy.
func readyVMBackup(t *testing.T, db *Postgres, name string) (domain.VirtualMachine, domain.Volume, domain.Backup) {
	t.Helper()
	ctx := t.Context()
	vm := createTestVM(t, db, ctx, "platform", name)
	v := createTestVolume(t, db, ctx, "platform", name+"-data")
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateVMBackup(ctx, "platform", name+"-b", vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}, {File: "disk-1.img.gz"}}, ""); err != nil {
		t.Fatal(err)
	}
	b, err = db.GetBackup(ctx, "platform", b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return vm, v, b
}

// A VM made from a backup has the backup's size, firmware and disks, no first-boot setup, and a volume for each
// backed-up volume, attached in the backup's order. Until the line has filled them it does not start or change.
func TestVMRestoreWaitsToBeFilled(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	src, srcVolume, b := readyVMBackup(t, db, "vrs-"+sfx)
	plan, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vrn-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	vm := plan.VirtualMachine
	if !plan.FromBackup || plan.CloudInit != nil || plan.MountVolumes || vm.RestoreState != domain.RestoreQueued || vm.SourceBackupID != b.ID ||
		vm.CPU != src.CPU || vm.MemoryBytes != src.MemoryBytes || vm.RootDiskBytes != src.RootDiskBytes || vm.ImageID != src.ImageID ||
		vm.MachineTypeID != src.MachineTypeID || vm.Firmware != src.Firmware || vm.OSType != src.OSType || vm.RootDiskGeneration != 0 {
		t.Fatalf("plan %+v of %+v", plan, src)
	}
	// The backed-up volume is still there, so its copy is named after the VM too.
	if len(plan.Volumes) != 1 {
		t.Fatalf("volumes %+v", plan.Volumes)
	}
	nv := plan.Volumes[0]
	if nv.Name != srcVolume.Name+"-vrn-"+sfx || nv.VMID != vm.ID || nv.SizeBytes != srcVolume.SizeBytes || nv.RestoreState != domain.RestoreQueued ||
		nv.SourceBackupID != b.ID || nv.DiskGeneration != 0 {
		t.Fatalf("volume %+v", nv)
	}
	if _, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vrn-" + sfx}, b); !errors.Is(err, ErrVirtualMachineNameTaken) {
		t.Fatalf("same name: %v", err)
	}

	locked := func(when string, deletable bool) {
		t.Helper()
		if err := db.CheckVMFree(ctx, "platform", vm.ID); !errors.Is(err, ErrVMRestoring) {
			t.Errorf("%s: check: %v", when, err)
		}
		if err := db.DetachVolume(ctx, "platform", nv.ID); !errors.Is(err, ErrVMRestoring) {
			t.Errorf("%s: detach: %v", when, err)
		}
		if _, err := db.CreateVMBackup(ctx, "platform", "vrbb-"+sfx, vm.ID, "admin"); !errors.Is(err, ErrVMRestoring) {
			t.Errorf("%s: back up: %v", when, err)
		}
		if _, err := db.AcceptRestore(ctx, "platform", nv.ID); err == nil {
			t.Errorf("%s: its volume kept alone", when)
		}
		if _, err := db.CancelRestore(ctx, "platform", nv.ID); err == nil {
			t.Errorf("%s: its volume cancelled alone", when)
		}
		err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil)
		if deletable != (err == nil) || !deletable && !errors.Is(err, ErrVMRestoring) {
			t.Errorf("%s: delete: %v", when, err)
		}
	}
	locked("queued", false)
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); !errors.Is(err, ErrBackupInUse) || !strings.Contains(err.Error(), "vrn-"+sfx) {
		t.Fatalf("delete the backup: %v", err)
	}

	w, ok, err := db.NextBackupWork(ctx)
	if err != nil || !ok || w.Kind != BackupWorkRestoreVM || w.VM.ID != vm.ID || len(w.Volumes) != 1 || w.Volumes[0].ID != nv.ID || w.Backup.ID != b.ID {
		t.Fatalf("next: %+v %v %v", w, ok, err)
	}
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	cur, err := db.CurrentBackupWork(ctx)
	if err != nil || cur.Kind != BackupWorkRestoreVM || cur.ID != vm.ID || cur.VM.RestoreState != domain.RestoreRunning ||
		len(cur.Volumes) != 1 || cur.Volumes[0].RestoreState != domain.RestoreRunning || cur.Backup.ID != b.ID {
		t.Fatalf("current %+v %v", cur, err)
	}
	locked("running", false)
	if err := db.FinishVMRestore(ctx, vm.ID, ""); err != nil {
		t.Fatal(err)
	}
	if cur, _ := db.CurrentBackupWork(ctx); cur.Busy {
		t.Fatal("line still busy")
	}
	if got := mustVM(t, db, vm.ID); got.RestoreState != "" || got.SourceBackupID != b.ID {
		t.Fatalf("filled VM %+v", got)
	}
	if got := mustVolume(t, db, nv.ID); got.RestoreState != "" {
		t.Fatalf("filled volume %+v", got)
	}
	if err := db.CheckVMFree(ctx, "platform", vm.ID); err != nil {
		t.Fatalf("once filled: %v", err)
	}
}

// A VM whose disks may hold data it was not filled with is held, its volumes with it, until its owner keeps it as it
// is or deletes it; one that failed can only be deleted. Its volumes go with it.
func TestHeldOrFailedVMRestore(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "vhs-"+sfx)
	start := func(name string) domain.VirtualMachineProvisioningPlan {
		t.Helper()
		plan, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: name}, b)
		if err != nil {
			t.Fatal(err)
		}
		w, ok, err := db.NextBackupWork(ctx)
		if err != nil || !ok || w.VM.ID != plan.VirtualMachine.ID {
			t.Fatalf("next %+v %v %v", w, ok, err)
		}
		if err := db.StartBackupWork(ctx, w); err != nil {
			t.Fatal(err)
		}
		return plan
	}
	held := start("vh-" + sfx)
	if err := db.HoldVMRestore(ctx, held.VirtualMachine.ID, "disk 1 (data) already holds data"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := db.CurrentBackupWork(ctx); cur.Busy {
		t.Fatal("line still busy")
	}
	got := mustVM(t, db, held.VirtualMachine.ID)
	if got.RestoreState != domain.RestoreHeld || got.RestoreError != "disk 1 (data) already holds data" {
		t.Fatalf("held %+v", got)
	}
	if v := mustVolume(t, db, held.Volumes[0].ID); v.RestoreState != domain.RestoreHeld {
		t.Fatalf("its volume %+v", v)
	}
	// The refusal leaves out the restore's own words, which are for admins: the VM's restoreReason says why.
	if err := db.CheckVMFree(ctx, "platform", got.ID); !errors.Is(err, ErrVMRestoring) || !strings.Contains(err.Error(), "held") ||
		strings.Contains(err.Error(), "already holds data") {
		t.Fatalf("start a held VM: %v", err)
	}
	if _, err := db.AcceptVMRestore(ctx, "platform", "platform-nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("keep another: %v", err)
	}
	kept, err := db.AcceptVMRestore(ctx, "platform", got.ID)
	if err != nil || kept.RestoreState != "" || kept.RestoreError != "" {
		t.Fatalf("keep it: %+v %v", kept, err)
	}
	if v := mustVolume(t, db, held.Volumes[0].ID); v.RestoreState != "" {
		t.Fatalf("its volume once kept %+v", v)
	}
	if err := db.CheckVMFree(ctx, "platform", got.ID); err != nil {
		t.Fatalf("start once kept: %v", err)
	}

	failed := start("vf-" + sfx)
	if _, err := db.AcceptVMRestore(ctx, "platform", failed.VirtualMachine.ID); !errors.Is(err, ErrVMRestoring) {
		t.Fatalf("keep a running one: %v", err)
	}
	if err := db.FinishVMRestore(ctx, failed.VirtualMachine.ID, "disk 0 differs from its backup"); err != nil {
		t.Fatal(err)
	}
	if got := mustVM(t, db, failed.VirtualMachine.ID); got.RestoreState != domain.RestoreFailed || got.RestoreError != "disk 0 differs from its backup" {
		t.Fatalf("failed %+v", got)
	}
	if err := db.CheckVMFree(ctx, "platform", failed.VirtualMachine.ID); !errors.Is(err, ErrVMRestoring) || strings.Contains(err.Error(), "differs") {
		t.Fatalf("start a failed one: %v", err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", failed.VirtualMachine.ID, nil); err != nil {
		t.Fatalf("delete a failed one: %v", err)
	}
}

// Cancelling a VM made from a backup: one waiting is left for the caller to delete at once; one being filled waits
// for the line to stop its pod, and then fails as cancelled.
func TestCancelVMRestore(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "vcs-"+sfx)
	queued, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vcq-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	vm, err := db.CancelVMRestore(ctx, "platform", queued.VirtualMachine.ID)
	if err != nil || vm.RestoreState != domain.RestoreQueued {
		t.Fatalf("cancel a waiting one: %+v %v", vm, err)
	}
	if err := db.FailQueuedVMRestore(ctx, vm.ID, RestoreCancelled); err != nil {
		t.Fatal(err)
	}
	if v := mustVolume(t, db, queued.Volumes[0].ID); v.RestoreState != domain.RestoreFailed {
		t.Fatalf("its volume %+v", v)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); err != nil {
		t.Fatalf("delete it: %v", err)
	}
	if _, ok, _ := db.NextBackupWork(ctx); ok {
		t.Fatal("a cancelled restore is still to do")
	}

	running, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vcr-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	w, _, _ := db.NextBackupWork(ctx)
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	if vm, err := db.CancelVMRestore(ctx, "platform", running.VirtualMachine.ID); err != nil || vm.RestoreState != domain.RestoreCancelling {
		t.Fatalf("cancel a running one: %+v %v", vm, err)
	}
	if err := db.FinishVMRestore(ctx, running.VirtualMachine.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := mustVM(t, db, running.VirtualMachine.ID); got.RestoreState != domain.RestoreFailed || got.RestoreError != RestoreCancelled {
		t.Fatalf("cancelled %+v", got)
	}
	if _, err := db.CancelVMRestore(ctx, "platform", running.VirtualMachine.ID); !errors.Is(err, ErrRestoreNotRunning) {
		t.Fatalf("cancel an ended one: %v", err)
	}
}

// Only a ready backup of a VM makes a VM.
func TestVMRestoreNeedsAReadyVMBackup(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	volumeBackup := readyStoreBackup(t, db, ctx, "vnb-"+sfx)
	if _, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vnv-" + sfx}, volumeBackup); !errors.Is(err, ErrBackupNotVM) {
		t.Fatalf("from a volume's backup: %v", err)
	}
	vm := createTestVM(t, db, ctx, "platform", "vnq-"+sfx)
	queued, err := db.CreateVMBackup(ctx, "platform", "vnqb-"+sfx, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vnn-" + sfx}, queued); !errors.Is(err, ErrBackupNotReady) {
		t.Fatalf("from a waiting backup: %v", err)
	}
	if _, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "Bad Name"}, queued); err == nil {
		t.Fatal("a bad name")
	}
}

// A VM made from a backup whose filling failed or is held goes with the volumes it was made with, when its delete
// takes them: their state is the VM's, and it has ended.
func TestARestoredVMTakesItsVolumesWithIt(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "vgo-"+sfx)
	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vgm-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FailQueuedVMRestore(ctx, made.VirtualMachine.ID, RestoreCancelled); err != nil {
		t.Fatal(err)
	}
	ids := []string{made.Volumes[0].ID}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", made.VirtualMachine.ID, ids); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteVolumeWithVM(ctx, "platform", ids[0], made.VirtualMachine.ID, func(domain.Volume) error { return nil }); err != nil {
		t.Fatalf("delete its volume with it: %v", err)
	}
	if _, err := db.GetVolume(ctx, "platform", ids[0]); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("the volume is still there: %v", err)
	}
}

// A VM's backup is made into a VM, not into a volume.
func TestAVMBackupIsNotMadeIntoAVolume(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "vnv-"+sfx)
	if _, err := db.CreateVolumeFromBackup(ctx, "platform", "vnv-new-"+sfx, b); !errors.Is(err, ErrBackupNotVolume) {
		t.Fatalf("made a volume of it: %v", err)
	}
}

// A VM made from a backup keeps the name its guest had: the backup's, or for a backup that has none, its VM's ID,
// which the guest was named after. A backup of it hands the same name on.
func TestARestoredVMKeepsItsGuestsName(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	src, _, b := readyVMBackup(t, db, "vhn-"+sfx)
	if b.VM.Hostname != src.ID {
		t.Fatalf("the backup took %q as its guest's name, not %q", b.VM.Hostname, src.ID)
	}
	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vhm-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	if made.VirtualMachine.GuestHostname != src.ID {
		t.Fatalf("made with the guest name %q", made.VirtualMachine.GuestHostname)
	}
	w := domain.BackupWork{Kind: BackupWorkRestoreVM, Backup: b, VM: made.VirtualMachine, Volumes: made.Volumes}
	if err := db.StartBackupWork(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishVMRestore(ctx, made.VirtualMachine.ID, ""); err != nil {
		t.Fatal(err)
	}
	again, err := db.CreateVMBackup(ctx, "platform", "vhm-b-"+sfx, made.VirtualMachine.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if again.VM.Hostname != src.ID {
		t.Fatalf("its backup took %q", again.VM.Hostname)
	}
	old := b
	old.VM.Hostname = ""
	made, err = db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "vho-" + sfx}, old)
	if err != nil {
		t.Fatal(err)
	}
	if made.VirtualMachine.GuestHostname != b.SourceID {
		t.Fatalf("from a backup without a guest name: %q", made.VirtualMachine.GuestHostname)
	}
}

// A disk does not grow while a backup reads it or a restore fills it: the copy would not match the disk, or the
// filling would not fit what it fills.
func TestADiskDoesNotGrowWhileBackedUpOrRestored(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	free := createTestVolume(t, db, ctx, "platform", "gbf-"+sfx)
	b, err := db.CreateBackup(ctx, "platform", "gbf-b-"+sfx, free, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowVolume(ctx, "platform", free.ID, free.SizeBytes+1<<30); !errors.Is(err, ErrBackupInProgress) {
		t.Errorf("a volume whose backup waits: %v", err)
	}
	if _, err := db.CreateVolumeFromBackup(ctx, "platform", "gbr-"+sfx, b); err == nil {
		t.Fatal("made a volume of a backup that is not ready")
	}

	// A VM's backup holds its root disk and its volumes.
	vm, v, vb := readyVMBackup(t, db, "gbv-"+sfx)
	_, err = db.CreateVMBackup(ctx, "platform", "gbv-c-"+sfx, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowRootDisk(ctx, "platform", vm.ID, vm.RootDiskBytes+1<<30); !errors.Is(err, ErrBackupInProgress) {
		t.Errorf("a root disk whose VM's backup waits: %v", err)
	}
	if _, err := db.GrowVolume(ctx, "platform", v.ID, v.SizeBytes+1<<30); !errors.Is(err, ErrBackupInProgress) {
		t.Errorf("a volume whose VM's backup waits: %v", err)
	}

	// A VM made from a backup, and its volumes, while they are filled, held or failed.
	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "gbm-" + sfx}, vb)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		if _, err := db.GrowRootDisk(ctx, "platform", made.VirtualMachine.ID, made.VirtualMachine.RootDiskBytes+1<<30); !errors.Is(err, ErrVMRestoring) {
			t.Errorf("%s: its root disk: %v", when, err)
		}
		if _, err := db.GrowVolume(ctx, "platform", made.Volumes[0].ID, made.Volumes[0].SizeBytes+1<<30); err == nil {
			t.Errorf("%s: its volume grew", when)
		}
	}
	check("queued")
	if err := db.HoldQueuedVMRestore(ctx, made.VirtualMachine.ID, "looked at"); err != nil {
		t.Fatal(err)
	}
	check("held")
}

// A disk grown after its backup was made is restored at the size the backup records: what the backup holds fills it.
func TestADiskGrownSinceItsBackupIsRestoredAtTheBackupsSize(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	vm, v, b := readyVMBackup(t, db, "gsb-"+sfx)
	if _, err := db.GrowRootDisk(ctx, "platform", vm.ID, vm.RootDiskBytes+1<<30); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GrowVolume(ctx, "platform", v.ID, v.SizeBytes+1<<30); err != nil {
		t.Fatal(err)
	}
	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "gsm-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	if made.VirtualMachine.RootDiskBytes != vm.RootDiskBytes || made.Volumes[0].SizeBytes != v.SizeBytes {
		t.Fatalf("restored at %d and %d, backed up at %d and %d", made.VirtualMachine.RootDiskBytes, made.Volumes[0].SizeBytes,
			vm.RootDiskBytes, v.SizeBytes)
	}
}

// However a restore of a VM ended, cancelled, failed or held, the VM's delete takes its volumes with it to the end.
func TestEveryEndedRestoreLetsItsVolumesGoWithTheVM(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "vend-"+sfx)
	running := func(id string, made domain.VirtualMachineProvisioningPlan) {
		w := domain.BackupWork{Kind: BackupWorkRestoreVM, Backup: b, VM: made.VirtualMachine, Volumes: made.Volumes}
		if err := db.StartBackupWork(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	for name, end := range map[string]func(string, domain.VirtualMachineProvisioningPlan) error{
		"cancelled while queued": func(id string, _ domain.VirtualMachineProvisioningPlan) error {
			return db.FailQueuedVMRestore(ctx, id, RestoreCancelled)
		},
		"cancelled while running": func(id string, made domain.VirtualMachineProvisioningPlan) error {
			running(id, made)
			if _, err := db.CancelVMRestore(ctx, "platform", id); err != nil {
				return err
			}
			return db.FinishVMRestore(ctx, id, "")
		},
		"failed": func(id string, made domain.VirtualMachineProvisioningPlan) error {
			running(id, made)
			return db.FinishVMRestore(ctx, id, "disk 0 differs from its backup")
		},
		"held": func(id string, _ domain.VirtualMachineProvisioningPlan) error {
			return db.HoldQueuedVMRestore(ctx, id, "looked at")
		},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: fmt.Sprintf("ve%d-%s", len(name), sfx)}, b)
			if err != nil {
				t.Fatal(err)
			}
			id := made.VirtualMachine.ID
			if err := end(id, made); err != nil {
				t.Fatal(err)
			}
			ids := []string{made.Volumes[0].ID}
			if err := db.MarkVirtualMachineDeleting(ctx, "platform", id, ids); err != nil {
				t.Fatalf("mark the VM deleting: %v", err)
			}
			if err := db.DeleteVolumeWithVM(ctx, "platform", ids[0], id, func(domain.Volume) error { return nil }); err != nil {
				t.Fatalf("delete its volume with it: %v", err)
			}
			if _, err := db.GetVolume(ctx, "platform", ids[0]); !errors.Is(err, ErrVolumeNotFound) {
				t.Fatalf("the volume is still there: %v", err)
			}
		})
	}
}

// A backup whose store is lost for good can have its record forgotten: not while it is copied or its files are being
// deleted by the line, nor while something is being made from it.
func TestABackupsRecordIsForgottenOnlyWhenNothingUsesIt(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	_, _, b := readyVMBackup(t, db, "fgt-"+sfx)

	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "fgm-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ForgetBackup(ctx, "platform", b.ID); !errors.Is(err, ErrBackupInUse) {
		t.Fatalf("a backup a VM is made from: %v", err)
	}
	if err := db.FailQueuedVMRestore(ctx, made.VirtualMachine.ID, RestoreCancelled); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", made.VirtualMachine.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteVirtualMachine(ctx, "platform", made.VirtualMachine.ID); err != nil {
		t.Fatal(err)
	}
	for _, v := range made.Volumes {
		if err := db.DeleteVolume(ctx, "platform", v.ID, func(domain.Volume) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}

	// Its files being deleted by the line: not until the line lets it go.
	if err := db.MarkBackupDeleting(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkDelete, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ForgetBackup(ctx, "platform", b.ID); !errors.Is(err, ErrBackupLineBusy) {
		t.Fatalf("a backup the line deletes now: %v", err)
	}
	if err := db.FailBackupDelete(ctx, b.ID, "the store does not answer"); err != nil {
		t.Fatal(err)
	}
	gone, err := db.ForgetBackup(ctx, "platform", b.ID)
	if err != nil {
		t.Fatalf("a backup waiting to be deleted again: %v", err)
	}
	if gone.ID != b.ID || gone.Name != b.Name {
		t.Fatalf("forgot %+v", gone)
	}
	if _, err := db.GetBackup(ctx, "platform", b.ID); !errors.Is(err, ErrBackupNotFound) {
		t.Fatalf("the record is still there: %v", err)
	}
}

func TestABackupBeingCopiedIsNotForgotten(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "fgc-"+sfx)
	b, err := db.CreateVMBackup(ctx, "platform", "fgc-b-"+sfx, vm.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ForgetBackup(ctx, "platform", b.ID); !errors.Is(err, ErrBackupBeingCopied) {
		t.Fatalf("a backup waiting to be copied: %v", err)
	}
}

// A VM installed from an ISO is backed up with its ISO in, as a backup reads only its root disk and volumes. A VM made
// from that backup has no ISO in its drive, so it boots its own disk and not the installer again.
func TestAVMInstalledFromAnISOIsRestoredWithoutIt(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	iso := registerReadyISO(t, db, ctx, "bki-"+sfx)
	plan := isoVM(t, db, ctx, "bki-"+sfx, domain.BootFromISO{ISO: iso.ID, OSType: "linux"})
	if !plan.VirtualMachine.InstallISOAttached {
		t.Fatal("the ISO is not in")
	}
	b, err := db.CreateVMBackup(ctx, "platform", "bki-b-"+sfx, plan.VirtualMachine.ID, "admin")
	if err != nil {
		t.Fatalf("back up a VM with its ISO in: %v", err)
	}
	if len(b.Parts) != 1 || b.Parts[0].Kind != domain.BackupPartRootDisk {
		t.Fatalf("the backup reads %+v", b.Parts)
	}
	if err := db.StartBackupWork(ctx, domain.BackupWork{Kind: BackupWorkBackup, Backup: b}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishBackup(ctx, b.ID, []domain.BackupDisk{{File: "disk-0.img.gz"}}, ""); err != nil {
		t.Fatal(err)
	}
	if b, err = db.GetBackup(ctx, "platform", b.ID); err != nil {
		t.Fatal(err)
	}
	made, err := db.CreateVMFromBackup(ctx, "platform", domain.RestoreVMInput{Name: "bkr-" + sfx}, b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", made.VirtualMachine.ID) })
	if made.InstallISO != nil || made.DriverISO != nil || made.VirtualMachine.InstallISOAttached || made.VirtualMachine.DriverISOImageID != "" {
		t.Fatalf("the VM made has an ISO: install %v driver %v attached %t", made.InstallISO, made.DriverISO, made.VirtualMachine.InstallISOAttached)
	}
}
