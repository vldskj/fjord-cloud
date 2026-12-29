package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func openVolumeTestDB(t *testing.T) (*Postgres, context.Context, string) {
	t.Helper()
	db, _ := openStoreTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	// Random, not the clock: the test database keeps what earlier runs made, and the clock's last digits repeat.
	return db, ctx, fmt.Sprintf("%09d", rand.IntN(1_000_000_000))
}

func createTestVM(t *testing.T, db *Postgres, ctx context.Context, projectID, name string) domain.VirtualMachine {
	t.Helper()
	plan, err := db.CreateVirtualMachine(ctx, projectID, domain.CreateVirtualMachineInput{Name: name, ImageID: "platform-cirros", MachineTypeID: "small"})
	if err != nil {
		t.Fatalf("create vm %s: %v", name, err)
	}
	return plan.VirtualMachine
}

func createTestVolume(t *testing.T, db *Postgres, ctx context.Context, projectID, name string) domain.Volume {
	t.Helper()
	v, err := db.CreateVolume(ctx, projectID, domain.CreateVolumeInput{Name: name, SizeGiB: 1})
	if err != nil {
		t.Fatalf("create volume %s: %v", name, err)
	}
	return v
}

func TestCreateVolumeChecksNameAndSize(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	for _, size := range []int{0, 1025} {
		if _, err := db.CreateVolume(ctx, "platform", domain.CreateVolumeInput{Name: "sz-" + sfx, SizeGiB: size}); !errors.Is(err, ErrVolumeSizeOutOfRange) {
			t.Fatalf("size %d: expected ErrVolumeSizeOutOfRange, got %v", size, err)
		}
	}
	for _, name := range []string{"", "Upper", "under_score", "-lead", "trail-"} {
		if _, err := db.CreateVolume(ctx, "platform", domain.CreateVolumeInput{Name: name, SizeGiB: 1}); !errors.Is(err, ErrVolumeNameInvalid) {
			t.Fatalf("name %q: expected ErrVolumeNameInvalid, got %v", name, err)
		}
	}
	v, err := db.CreateVolume(ctx, "platform", domain.CreateVolumeInput{Name: "data-" + sfx, SizeGiB: 20})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if v.SizeBytes != 20<<30 || !strings.HasPrefix(v.ID, "platform-data-"+sfx+"-") || v.ProjectID != "platform" || v.VMID != "" || v.CreatedAt.IsZero() {
		t.Fatalf("unexpected volume %+v", v)
	}
	if _, err := db.CreateVolume(ctx, "platform", domain.CreateVolumeInput{Name: "data-" + sfx, SizeGiB: 5}); !errors.Is(err, ErrVolumeNameTaken) {
		t.Fatalf("expected ErrVolumeNameTaken, got %v", err)
	}
	// Another project may use the same name.
	if _, err := db.CreateVolume(ctx, "data", domain.CreateVolumeInput{Name: "data-" + sfx, SizeGiB: 5}); err != nil {
		t.Fatalf("same name in another project: %v", err)
	}
	got, err := db.GetVolume(ctx, "platform", v.ID)
	if err != nil || got.ID != v.ID || got.SizeBytes != v.SizeBytes {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := db.GetVolume(ctx, "data", v.ID); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("get from other project: expected ErrVolumeNotFound, got %v", err)
	}
	list, err := db.ListVolumes(ctx, "platform")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, x := range list {
		if x.ProjectID != "platform" {
			t.Fatalf("list leaked another project's volume %+v", x)
		}
		found = found || x.ID == v.ID
	}
	if !found {
		t.Fatalf("created volume missing from list")
	}
}

func TestAttachVolumeLimitAndProject(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "att-"+sfx)
	other := createTestVM(t, db, ctx, "platform", "att2-"+sfx)
	dataVM := createTestVM(t, db, ctx, "data", "att3-"+sfx)

	v := createTestVolume(t, db, ctx, "platform", "a0-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, dataVM.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attach to another project's VM: expected ErrNotFound, got %v", err)
	}
	if err := db.AttachVolume(ctx, "data", v.ID, dataVM.ID); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("attach another project's volume: expected ErrVolumeNotFound, got %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach again to the same VM should succeed, got %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, other.ID); !errors.Is(err, ErrVolumeOtherVM) {
		t.Fatalf("expected ErrVolumeOtherVM, got %v", err)
	}
	for i := 1; i < domain.MaxVolumesPerVM; i++ {
		w := createTestVolume(t, db, ctx, "platform", fmt.Sprintf("a%d-%s", i, sfx))
		if err := db.AttachVolume(ctx, "platform", w.ID, vm.ID); err != nil {
			t.Fatalf("attach #%d: %v", i+1, err)
		}
	}
	ninth := createTestVolume(t, db, ctx, "platform", "a9-"+sfx)
	if err := db.AttachVolume(ctx, "platform", ninth.ID, vm.ID); !errors.Is(err, ErrVolumeLimitReached) {
		t.Fatalf("9th attach: expected ErrVolumeLimitReached, got %v", err)
	}
	attached, err := db.ListVolumesOfVM(ctx, "platform", vm.ID)
	if err != nil || len(attached) != domain.MaxVolumesPerVM {
		t.Fatalf("expected %d attached volumes, got %d (%v)", domain.MaxVolumesPerVM, len(attached), err)
	}
}

func TestDeleteAttachedVolumeIsRefused(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "del-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "del-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); !errors.Is(err, ErrVolumeAttached) {
		t.Fatalf("expected ErrVolumeAttached, got %v", err)
	}
	if err := db.DetachVolume(ctx, "platform", v.ID); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if err := db.DetachVolume(ctx, "platform", v.ID); err != nil {
		t.Fatalf("detach again should succeed, got %v", err)
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); err != nil {
		t.Fatalf("delete detached: %v", err)
	}
	if err := db.DeleteVolume(ctx, "platform", v.ID, noCluster); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("delete twice: expected ErrVolumeNotFound, got %v", err)
	}
}

func TestDeletingVMDetachesItsVolumes(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "gone-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "keep-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := db.DeleteVirtualMachine(ctx, "platform", vm.ID); err != nil {
		t.Fatalf("delete vm: %v", err)
	}
	got, err := db.GetVolume(ctx, "platform", v.ID)
	if err != nil {
		t.Fatalf("volume should remain after VM delete: %v", err)
	}
	if got.VMID != "" {
		t.Fatalf("expected volume detached after VM delete, got vm %q", got.VMID)
	}
}

func noCluster(domain.Volume) error { return nil }

// A name deleted and created again must get a new ID, so the new volume never lands on the old one's
// DataVolume while the cluster is still removing it.
func TestRecreatedVolumeGetsNewID(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	first := createTestVolume(t, db, ctx, "platform", "again-"+sfx)
	if err := db.DeleteVolume(ctx, "platform", first.ID, noCluster); err != nil {
		t.Fatal(err)
	}
	second := createTestVolume(t, db, ctx, "platform", "again-"+sfx)
	if second.ID == first.ID {
		t.Fatalf("recreated volume reused ID %q", first.ID)
	}
}

// The cluster delete runs while the row is locked; if it fails the row stays, and an attached volume never
// reaches it.
func TestDeleteVolumeRunsClusterDeleteUnderLock(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "lock-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "lock-"+sfx)
	boom := errors.New("cluster down")
	if err := db.DeleteVolume(ctx, "platform", v.ID, func(domain.Volume) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("expected cluster error, got %v", err)
	}
	if _, err := db.GetVolume(ctx, "platform", v.ID); err != nil {
		t.Fatalf("row must stay when the cluster delete fails: %v", err)
	}
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := db.DeleteVolume(ctx, "platform", v.ID, func(domain.Volume) error { called = true; return nil }); !errors.Is(err, ErrVolumeAttached) || called {
		t.Fatalf("attached: err %v, cluster delete called %v", err, called)
	}
}

// A panic while the cluster is asked lets the row and the connection go, and changes nothing.
func TestAPanicInTheClusterLetsTheVolumeGo(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	v := createTestVolume(t, db, ctx, "platform", "panic-"+sfx)
	func() {
		defer func() { _ = recover() }()
		_ = db.DeleteVolume(ctx, "platform", v.ID, func(domain.Volume) error { panic("broken") })
	}()
	if n := db.pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections are still in use", n)
	}
	soon, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := db.DeleteVolume(soon, "platform", v.ID, func(domain.Volume) error { return nil }); err != nil {
		t.Errorf("deleting it after that: %v", err)
	}
}

// A VM's delete may take some of its volumes with it: only those it still holds, only those it was asked for, and
// only for the delete that asked.
func TestVolumesMarkedToGoWithVM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "with-"+sfx)
	other := createTestVM(t, db, ctx, "platform", "other-"+sfx)
	a := createTestVolume(t, db, ctx, "platform", "wa-"+sfx)
	b := createTestVolume(t, db, ctx, "platform", "wb-"+sfx)
	c := createTestVolume(t, db, ctx, "platform", "wc-"+sfx)
	for _, v := range []domain.Volume{a, b} {
		if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AttachVolume(ctx, "platform", c.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	ids := func() []string {
		t.Helper()
		got, err := db.ListVolumesGoingWithVM(ctx, "platform", vm.ID)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, v := range got {
			out = append(out, v.ID)
		}
		return out
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("volumes going before any delete: %v", got)
	}
	// Another VM's volume is left out.
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, []string{a.ID, c.ID}); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if got := ids(); len(got) != 1 || got[0] != a.ID {
		t.Fatalf("expected only %s to go, got %v", a.ID, got)
	}
	if got, err := db.GetVirtualMachine(ctx, "platform", vm.ID); err != nil || got.Status != domain.VirtualMachineDeleting {
		t.Fatalf("vm not deleting: %+v %v", got, err)
	}
	// Asking again replaces the marks, as the newest delete is the one that counts.
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, []string{b.ID}); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 1 || got[0] != b.ID {
		t.Fatalf("expected only %s to go, got %v", b.ID, got)
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("expected no volumes to go, got %v", got)
	}
}

// A mark left by a delete that did not count, such as one an earlier API wrote before the VM was deleted by an API that
// does not know marks, is not taken for the delete under way.
func TestOldMarkDoesNotGoWithANewDelete(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "old-"+sfx)
	v := createTestVolume(t, db, ctx, "platform", "old-"+sfx)
	if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE volumes SET going_with_vm = 'left-over' WHERE id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET status = 'Deleting' WHERE id = $1`, vm.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ListVolumesGoingWithVM(ctx, "platform", vm.ID); err != nil || len(got) != 0 {
		t.Fatalf("an old mark goes: %v %v", got, err)
	}
	if err := db.DeleteVolumeWithVM(ctx, "platform", v.ID, vm.ID, noCluster); !errors.Is(err, ErrVolumeAttached) {
		t.Fatalf("expected an old mark refused, got %v", err)
	}
}

// A volume detached or attached again after it was marked is not deleted with the VM.
func TestAttachAndDetachForgetVolumeGoingWithVM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	for _, change := range []string{"detach", "attach"} {
		vm := createTestVM(t, db, ctx, "platform", "fg-"+change+"-"+sfx)
		v := createTestVolume(t, db, ctx, "platform", "fg-"+change+"-"+sfx)
		if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, []string{v.ID}); err != nil {
			t.Fatal(err)
		}
		if change == "detach" {
			if err := db.DetachVolume(ctx, "platform", v.ID); err != nil {
				t.Fatal(err)
			}
		} else if _, err := db.pool.Exec(ctx, `UPDATE volumes SET vm_id = NULL WHERE id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET status = 'Running' WHERE id = $1`, vm.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET status = 'Deleting' WHERE id = $1`, vm.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := db.ListVolumesGoingWithVM(ctx, "platform", vm.ID); err != nil || len(got) != 0 {
			t.Fatalf("%s: expected no volumes to go, got %v, %v", change, got, err)
		}
	}
}

// Only a volume marked to go with its VM is deleted while attached to it, and one it keeps can be unmarked.
func TestDeleteVolumeWithVM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "dw-"+sfx)
	marked := createTestVolume(t, db, ctx, "platform", "dwm-"+sfx)
	kept := createTestVolume(t, db, ctx, "platform", "dwk-"+sfx)
	held := createTestVolume(t, db, ctx, "platform", "dwh-"+sfx)
	for _, v := range []domain.Volume{marked, kept, held} {
		if err := db.AttachVolume(ctx, "platform", v.ID, vm.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MarkVirtualMachineDeleting(ctx, "platform", vm.ID, []string{marked.ID, held.ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteVolumeWithVM(ctx, "platform", kept.ID, vm.ID, noCluster); !errors.Is(err, ErrVolumeAttached) {
		t.Fatalf("expected an unmarked volume refused, got %v", err)
	}
	var seen string
	if err := db.DeleteVolumeWithVM(ctx, "platform", marked.ID, vm.ID, func(v domain.Volume) error { seen = v.ID; return nil }); err != nil {
		t.Fatalf("delete marked: %v", err)
	}
	if seen != marked.ID {
		t.Fatalf("cluster delete saw %q", seen)
	}
	if _, err := db.GetVolume(ctx, "platform", marked.ID); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("expected the marked volume gone, got %v", err)
	}
	if err := db.KeepVolumeFromVMDelete(ctx, "platform", held.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ListVolumesGoingWithVM(ctx, "platform", vm.ID); err != nil || len(got) != 0 {
		t.Fatalf("a kept volume still goes: %v %v", got, err)
	}
}
