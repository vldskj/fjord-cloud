package store

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Attach, detach and release at the same moment: the database decides, and an address is never released while
// attached nor given two targets, nor a target two addresses.
func TestFloatingIPAttachDetachReleaseAtOnce(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "fiprace", 48)
	ranges := []domain.IPRange{{First: netip.MustParseAddr("203.0.114.1"), Last: netip.MustParseAddr("203.0.114.200")}}
	clean := func() { _, _ = db.pool.Exec(ctx, `DELETE FROM floating_ips WHERE address << '203.0.114.0/24'`) }
	clean()
	t.Cleanup(clean)
	vmID := network.ID + "-vm"
	if _, err := db.pool.Exec(ctx, `
INSERT INTO virtual_machines (id, project_id, name, image_id, machine_type_id, status, subnet_id, cpu, memory_bytes, root_disk_bytes)
SELECT $1, 'platform', 'web', 'platform-cirros', id, 'Running', $2, cpu, memory_bytes, root_disk_bytes FROM machine_types LIMIT 1`, vmID, subnet.ID); err != nil {
		t.Fatal(err)
	}
	target := domain.FloatingIPTarget{Type: "vm", ID: vmID, NetworkID: network.ID, PrivateIP: "10.48.1.5"}
	allocate := func() domain.FloatingIP {
		f, err := db.AllocateFloatingIP(ctx, "platform", ranges)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	both := func(a, b func() error) (error, error) {
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); errA = a() }()
		go func() { defer wg.Done(); errB = b() }()
		wg.Wait()
		return errA, errB
	}
	attach := func(f domain.FloatingIP) func() error {
		return func() error { _, err := db.AttachFloatingIP(ctx, "platform", f.ID, target); return err }
	}
	release := func(f domain.FloatingIP) func() error {
		return func() error { return db.ReleaseFloatingIP(ctx, "platform", f.ID) }
	}
	detach := func(f domain.FloatingIP) func() error {
		return func() error { return db.DetachFloatingIP(ctx, "platform", f.ID) }
	}
	exists := func(f domain.FloatingIP) (bool, bool) {
		got, err := db.GetFloatingIP(ctx, "platform", f.ID)
		if errors.Is(err, ErrNotFound) {
			return false, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true, got.Target != nil
	}

	for round := range 15 {
		// Two addresses for one VM: one gets it.
		a, b := allocate(), allocate()
		errA, errB := both(attach(a), attach(b))
		if (errA == nil) == (errB == nil) || !errors.Is(errors.Join(errA, errB), ErrTargetHasFloatingIP) {
			t.Fatalf("round %d, two addresses for one vm: %v / %v", round, errA, errB)
		}
		winner, loser := a, b
		if errA != nil {
			winner, loser = b, a
		}

		// Detach and release of the attached one: released only if detached first.
		errDetach, errRelease := both(detach(winner), release(winner))
		if errDetach != nil {
			t.Fatalf("round %d, detach: %v", round, errDetach)
		}
		if errRelease != nil && !errors.Is(errRelease, ErrFloatingIPAttached) {
			t.Fatalf("round %d, release beside a detach: %v", round, errRelease)
		}
		if found, attached := exists(winner); found == (errRelease == nil) || attached {
			t.Fatalf("round %d: after detach and release (%v): found %v attached %v", round, errRelease, found, attached)
		}
		if errRelease != nil {
			if err := release(winner)(); err != nil {
				t.Fatal(err)
			}
		}

		// Attach and release of a free one: one of the two wins, never both.
		errAttach, errRelease := both(attach(loser), release(loser))
		found, attached := exists(loser)
		switch {
		case errAttach == nil && errors.Is(errRelease, ErrFloatingIPAttached) && found && attached:
			if err := errors.Join(detach(loser)(), release(loser)()); err != nil {
				t.Fatal(err)
			}
		case errRelease == nil && errors.Is(errAttach, ErrNotFound) && !found:
		default:
			t.Fatalf("round %d, attach beside a release: %v / %v, found %v attached %v", round, errAttach, errRelease, found, attached)
		}
	}
}
