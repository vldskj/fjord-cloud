package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func keyPair(name, print string) domain.KeyPair {
	return domain.KeyPair{Name: name, Type: "ED25519", Fingerprint: "SHA256:" + print, PublicKey: "ssh-ed25519 " + print + " " + name}
}

func TestKeyPairs(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "minji", "user", "platform")
	mustUser(t, db, "root", "admin")
	made, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "a"))
	if err != nil || made.ID == "" || made.Name != "web" || made.CreatedAt.IsZero() {
		t.Fatalf("%+v %v", made, err)
	}
	if _, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "b")); !errors.Is(err, ErrKeyPairNameTaken) {
		t.Errorf("the same name: %v", err)
	}
	if again, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "a")); err != nil || again != made {
		t.Errorf("sent again after the answer got lost: %+v %v", again, err)
	}
	var same KeyPairExistsError
	if _, err := db.CreateKeyPair(ctx, "minji", keyPair("other", "a")); !errors.As(err, &same) || same.Name != "web" {
		t.Errorf("the same key: %v", err)
	}
	if _, err := db.CreateKeyPair(ctx, "root", keyPair("web", "a")); err != nil {
		t.Errorf("of somebody else: %v", err)
	}
	if _, err := db.CreateKeyPair(ctx, "nobody", keyPair("web", "a")); !errors.Is(err, ErrNotFound) {
		t.Errorf("of nobody: %v", err)
	}
	if list, err := db.ListKeyPairs(ctx, "minji"); err != nil || len(list) != 1 || list[0] != made {
		t.Errorf("list: %+v %v", list, err)
	}
	if _, err := db.DeleteKeyPair(ctx, "root", made.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("an admin deletes another's: %v", err)
	}
	if name, err := db.DeleteKeyPair(ctx, "minji", made.ID); err != nil || name != "web" {
		t.Errorf("delete: %q %v", name, err)
	}
	if _, err := db.DeleteKeyPair(ctx, "minji", made.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
}

func TestKeyPairLimit(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "minji", "user")
	exec(t, db, `INSERT INTO key_pairs (id, user_id, name, type, fingerprint, public_key)
SELECT 'k' || n, 'minji', 'n' || n, 'ED25519', 'f' || n, 'k' FROM generate_series(1, $1) n`, MaxKeyPairs-1)
	var wait sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wait.Go(func() { _, results[i] = db.CreateKeyPair(ctx, "minji", keyPair(fmt.Sprint("new", i), fmt.Sprint(i))) })
	}
	wait.Wait()
	made := 0
	for _, err := range results {
		if err == nil {
			made++
		} else if !errors.Is(err, ErrTooManyKeyPairs) {
			t.Error(err)
		}
	}
	if list, _ := db.ListKeyPairs(ctx, "minji"); made != 1 || len(list) != MaxKeyPairs {
		t.Errorf("made %d, %d in all", made, len(list))
	}
}

func TestDeletedUserHasNoKeyPairs(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "minji", "user")
	if _, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "a")); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE users SET disabled = true WHERE id = 'minji'`)
	if list, _ := db.ListKeyPairs(ctx, "minji"); len(list) != 1 {
		t.Errorf("a disabled user has %d", len(list))
	}
	if err := db.DeleteUser(ctx, "minji"); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListKeyPairs(ctx, "minji"); err != nil || len(list) != 0 {
		t.Errorf("left: %+v %v", list, err)
	}
	if _, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "a")); !errors.Is(err, ErrNotFound) {
		t.Errorf("a new one: %v", err)
	}
}

func TestVirtualMachineWithKeyPair(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "minji", "user", "platform")
	mustUser(t, db, "root", "admin")
	exec(t, db, `INSERT INTO images (id, project_id, name, source_url, status, os_type) VALUES
('lin', 'platform', 'lin', 'http://x', 'Ready', 'linux'), ('win', 'platform', 'win', 'http://x', 'Ready', 'windows'),
('small', 'platform', 'small', 'http://x/cirros-0.6.2.img', 'Ready', 'linux')`)
	key, err := db.CreateKeyPair(ctx, "minji", keyPair("web", "a"))
	if err != nil {
		t.Fatal(err)
	}
	create := func(name, image, user string) (domain.VirtualMachineProvisioningPlan, error) {
		return db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{
			Name: name, ImageID: image, MachineTypeID: "small", CloudInit: &domain.CloudInitConfig{KeyPairID: key.ID}, RequestedBy: user})
	}
	plan, err := create("one", "lin", "minji")
	if err != nil || plan.CloudInit == nil || plan.CloudInit.SSHPublicKey != key.PublicKey || plan.CloudInit.Username != "cloudia" {
		t.Fatalf("%+v %v", plan.CloudInit, err)
	}
	if _, err := create("two", "lin", "root"); !errors.Is(err, ErrKeyPairNotFound) {
		t.Errorf("an admin takes another's: %v", err)
	}
	if _, err := create("three", "win", "minji"); !errors.Is(err, ErrKeyPairUnsupported) {
		t.Errorf("windows: %v", err)
	}
	if _, err := create("small", "small", "minji"); !errors.Is(err, ErrKeyPairUnsupported) {
		t.Errorf("an image without cloud-init: %v", err)
	}
	for _, given := range []domain.CloudInitConfig{{Username: "me"}, {Password: "pw"}, {SSHPublicKey: key.PublicKey}} {
		if _, err := db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: "small", ImageID: "small", MachineTypeID: "small", CloudInit: &given}); !errors.Is(err, ErrCloudInitUnsupported) {
			t.Errorf("%+v for an image without cloud-init: %v", given, err)
		}
	}
	if _, err := db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: "bare", ImageID: "small", MachineTypeID: "small", CloudInit: &domain.CloudInitConfig{Username: " "}}); err != nil {
		t.Errorf("nothing given: %v", err)
	}
	if err := db.DeleteVirtualMachine(ctx, "platform", "platform-bare"); err != nil {
		t.Fatal(err)
	}
	images, err := db.ListImages(ctx, "platform")
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range images {
		if image.NoCloudInit != (image.ID == "small" || image.ID == "platform-cirros") {
			t.Errorf("%s: NoCloudInit %v", image.ID, image.NoCloudInit)
		}
	}
	if _, err := db.DeleteKeyPair(ctx, "minji", key.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := create("four", "lin", "minji"); !errors.Is(err, ErrKeyPairNotFound) {
		t.Errorf("a deleted one: %v", err)
	}
	vms, err := db.ListVirtualMachines(ctx, "platform")
	if err != nil || len(vms) != 1 || vms[0].KeyPairName != "web" || vms[0].KeyPairFingerprint != key.Fingerprint {
		t.Errorf("the VM keeps what it got, and refused ones leave none: %+v %v", vms, err)
	}
}
