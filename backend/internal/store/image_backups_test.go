package store

import (
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// An image's list says how many VM backups make VMs from it, so that deleting it can warn that they could not be made
// into VMs any more: a project's own image in its list, a public image in the admin list. A backup being deleted no
// longer counts.
func TestImagesCountTheirVMBackups(t *testing.T) {
	db, ctx, sfx := backupTestDB(t)
	image, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "ib-" + sfx, OSType: "linux", SourceURL: "https://example.com/ib.qcow2"})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE images SET status = 'Ready', cache_status = 'Ready', cache_volume = 'image-' || id WHERE id = $1`, image.ID)
	plan, err := db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: "ibvm-" + sfx, ImageID: image.ID, MachineTypeID: "small"})
	if err != nil {
		t.Fatal(err)
	}
	projectCount := func() *int {
		t.Helper()
		images, err := db.ListImages(ctx, "platform")
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range images {
			if i.ID == image.ID {
				return i.VMBackups
			}
			if i.ID == "platform-cirros" && i.VMBackups != nil {
				t.Fatalf("a public image counts in a project's list: %v", *i.VMBackups)
			}
		}
		t.Fatal("the image is not listed")
		return nil
	}
	publicCount := func() int {
		t.Helper()
		images, err := db.ListPublicImages(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range images {
			if i.ID == "platform-cirros" && i.VMBackups != nil {
				return *i.VMBackups
			}
		}
		t.Fatal("cirros is not counted")
		return 0
	}
	if n := projectCount(); n == nil || *n != 0 {
		t.Fatalf("before a backup: %v", n)
	}
	b, err := db.CreateVMBackup(ctx, "platform", "ibb-"+sfx, plan.VirtualMachine.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if n := projectCount(); *n != 1 {
		t.Fatalf("with a backup: %d", *n)
	}
	publicBefore := publicCount()
	cirros := createTestVM(t, db, ctx, "platform", "ibc-"+sfx)
	cb, err := db.CreateVMBackup(ctx, "platform", "ibcb-"+sfx, cirros.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if n := publicCount(); n != publicBefore+1 {
		t.Fatalf("cirros with a backup: %d, %d before", n, publicBefore)
	}
	for _, id := range []string{b.ID, cb.ID} {
		if err := db.MarkBackupDeleting(ctx, "platform", id); err != nil {
			t.Fatal(err)
		}
	}
	if n := projectCount(); *n != 0 {
		t.Fatalf("with its backup being deleted: %d", *n)
	}
	if n := publicCount(); n != publicBefore {
		t.Fatalf("cirros with its backup being deleted: %d, %d before", n, publicBefore)
	}
}
