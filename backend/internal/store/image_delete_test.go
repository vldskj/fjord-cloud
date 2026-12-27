package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// While an image is being deleted its cache goes first: until its row has gone its name is taken, and a VM from it is
// refused at once. Waiting, each would keep a connection and its project's quota.
func TestImageCacheIsDeletedBeforeItsImage(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	in := domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.img"}
	image, err := db.CreateImage(ctx, "web", in)
	if err != nil {
		t.Fatal(err)
	}
	vm := func(name string) error {
		_, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: name, ImageID: image.ID, MachineTypeID: machineType, SubnetID: subnetID})
		return err
	}
	many := int(db.pool.Config().MaxConns) + 2
	made := make(chan error, many)
	err = db.DeleteImage(ctx, "web", image.ID, image.CreatedAt, func() {
		if _, err := db.CreateImage(ctx, "web", in); !errors.Is(err, ErrImageNameTaken) {
			t.Errorf("registering the name again: %v", err)
		}
		for i := range many {
			go func() { made <- vm(fmt.Sprint("vm", i)) }()
		}
		for deadline := time.Now().Add(10 * time.Second); len(made) != many && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		soon, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if _, err := db.ListImages(soon, "web"); err != nil {
			t.Errorf("with %d VMs asked for: %v", many, err)
		}
		if len(made) != many {
			t.Errorf("%d of %d VMs were answered", len(made), many)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	for range many {
		if err := <-made; !errors.Is(err, ErrImageDeleting) {
			t.Errorf("a VM from an image being deleted: %v", err)
		}
	}
	if err := vm("late"); !errors.Is(err, ErrImageNotFound) {
		t.Errorf("a VM from a deleted image: %v", err)
	}
}

// Nothing but a deletion refuses a VM from an image: not other VMs, nor the cache's loop, nor a deletion that is refused.
func TestVMsFromAnImageInUse(t *testing.T) {
	db, subnetID, machineType := quotaDB(t)
	ctx := context.Background()
	image, err := db.CreatePublicImage(ctx, domain.CreateImageInput{Name: "i", OSType: "linux", SourceURL: "https://example.com/a.img"})
	if err != nil {
		t.Fatal(err)
	}
	create := func(name string) error {
		_, err := db.CreateVirtualMachine(ctx, "web", domain.CreateVirtualMachineInput{Name: name, ImageID: image.ID, MachineTypeID: machineType, SubnetID: subnetID})
		return err
	}
	if err := create("first"); err != nil {
		t.Fatal(err)
	}
	// Another VM and the loop, neither committed yet.
	other, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err := imageForVM(ctx, other, "web", image.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `UPDATE images SET cache_status = 'Ready', cache_volume = 'v', progress = 5, virtual_size_bytes = 1 WHERE id = $1`, image.ID); err != nil {
		t.Fatal(err)
	}
	if err := create("second"); err != nil {
		t.Errorf("beside another VM and the cache's loop: %v", err)
	}
	if err := other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := db.DeletePublicImage(ctx, image.ID, time.Time{}, nil); !errors.Is(err, ErrImageInUse) {
				t.Errorf("delete: %v", err)
				return
			}
		}
	}()
	for i := range 100 {
		if err := create(fmt.Sprint("vm", i)); err != nil {
			t.Errorf("beside refused deletions: %v", err)
			break
		}
	}
	close(stop)
	<-stopped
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
