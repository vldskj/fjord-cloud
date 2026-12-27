package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// While an image is being deleted its cache goes first: until its row has gone no VM is made from it, and its name is
// taken.
func TestImageCacheIsDeletedBeforeItsImage(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	in := domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.img"}
	image, err := db.CreateImage(ctx, "web", in)
	if err != nil {
		t.Fatal(err)
	}
	vm := domain.CreateVirtualMachineInput{Name: "vm", ImageID: image.ID, MachineTypeID: machineType, SubnetID: subnetID}
	made := make(chan error, 1)
	err = db.DeleteImage(ctx, "web", image.ID, image.CreatedAt, func() {
		if _, err := db.CreateImage(ctx, "web", in); !errors.Is(err, ErrImageNameTaken) {
			t.Errorf("registering the name again: %v", err)
		}
		go func() {
			_, err := db.CreateVirtualMachine(ctx, "web", vm)
			made <- err
		}()
		select {
		case err := <-made:
			t.Errorf("the VM did not wait: %v", err)
			made <- err
		case <-time.After(300 * time.Millisecond):
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-made; !errors.Is(err, ErrImageNotFound) {
		t.Errorf("a VM from the deleted image: %v", err)
	}
}

// The cache of an image that stays, stays.
func TestImageThatStaysKeepsItsCache(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	image, err := db.CreateImage(ctx, "web", domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.img"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: "vm", ImageID: image.ID, MachineTypeID: machineType, SubnetID: subnetID}); err != nil {
		t.Fatal(err)
	}
	deleteCache := func() { t.Error("deleted the cache") }
	if err := db.DeleteImage(ctx, "web", image.ID, image.CreatedAt, deleteCache); !errors.Is(err, ErrImageInUse) {
		t.Error(err)
	}
	if err := db.DeleteImage(ctx, "web", image.ID, image.CreatedAt.Add(-time.Second), deleteCache); !errors.Is(err, ErrRecreated) {
		t.Error(err)
	}
	if err := db.DeletePublicImage(ctx, image.ID, time.Time{}, deleteCache); !errors.Is(err, ErrImageNotFound) {
		t.Error(err)
	}
}
