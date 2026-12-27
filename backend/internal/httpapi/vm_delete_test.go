package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) MarkVirtualMachineDeleting(_ context.Context, projectID string, vmID string) error {
	for i := range s.vms {
		if s.vms[i].ProjectID == projectID && s.vms[i].ID == vmID {
			s.vms[i].Status = domain.VirtualMachineDeleting
			return nil
		}
	}
	return storepkg.ErrNotFound
}

func (s *fakeCatalogStore) ListDeletingVirtualMachines(context.Context) ([]domain.VirtualMachine, error) {
	var vms []domain.VirtualMachine
	for _, vm := range s.vms {
		if vm.Status == domain.VirtualMachineDeleting {
			vms = append(vms, vm)
		}
	}
	return vms, nil
}

// A deleted VM stays, as Deleting, until the cluster has let it go, so it can still be forced off: its address and
// its row go only then.
func TestDeleteVirtualMachineWaitsForTheCluster(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.store.chosenIPs = map[string]string{"platform-web": "10.0.0.7"}
	held := map[string]bool{"platform-web": true}
	f.deps.StatusReader = fakeStatusReader{held: held}
	var loop *VMDeleteSync
	f.router, _, f.sync, _, _, loop, _, _, _ = NewRouterWithSyncs(f.deps)

	if rec := f.do("DELETE", "/vms/platform-web", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(f.store.vms) != 1 || f.store.vms[0].Status != domain.VirtualMachineDeleting || len(f.np.addressCalls) != 0 {
		t.Fatalf("after delete: %+v, calls %v", f.store.vms, f.np.addressCalls)
	}
	if rec := f.do("GET", "/vms/platform-web", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"Deleting"`) {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do("GET", "/vms", ""); !strings.Contains(rec.Body.String(), `"status":"Deleting"`) {
		t.Fatalf("list: %s", rec.Body)
	}
	for _, path := range []string{"/start", "/stop", "/restart"} {
		if rec := f.do("POST", "/vms/platform-web"+path, ""); rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_DELETING" {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := f.do("POST", "/vms/platform-web/force-stop", ""); rec.Code != http.StatusAccepted || len(f.vms.forceStoppedVMs) != 1 {
		t.Fatalf("force stop: %d %s", rec.Code, rec.Body)
	}
	// Asked again, the cluster is asked again.
	if rec := f.do("DELETE", "/vms/platform-web", ""); rec.Code != http.StatusAccepted || len(f.vms.deletedVMs) != 2 {
		t.Fatalf("delete again: %d %s, %d deletes", rec.Code, rec.Body, len(f.vms.deletedVMs))
	}

	loop.round(context.Background())
	if len(f.store.vms) != 1 || len(f.np.addressCalls) != 0 {
		t.Fatalf("gone while the cluster holds it: %+v, calls %v", f.store.vms, f.np.addressCalls)
	}
	held["platform-web"] = false
	// It gives the address back only under its VPC's lock, which a VM being made there holds.
	unlockVPC, err := loop.locks.lock(context.Background(), vpcLock("platform-app"))
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	loop.round(short)
	cancel()
	unlockVPC()
	if len(f.store.vms) != 1 || len(f.np.addressCalls) != 0 {
		t.Fatalf("gone while its VPC was locked: %+v, calls %v", f.store.vms, f.np.addressCalls)
	}
	loop.round(context.Background())
	if len(f.store.vms) != 0 || !slices.Equal(f.np.addressCalls, []string{"release a 10.0.0.7"}) {
		t.Fatalf("after the cluster let it go: %+v, calls %v", f.store.vms, f.np.addressCalls)
	}
}

type disksLeftProvisioner struct {
	recordingProvisioner
	fail bool
}

func (p *disksLeftProvisioner) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	p.recordingProvisioner.DeleteVirtualMachine(ctx, vm)
	if p.fail {
		return fmt.Errorf("%w: root disk: no", domain.ErrVMDisksLeft)
	}
	return nil
}

// Once the cluster has the VM's delete, the delete is under way even when a disk could not go yet: the VM is marked
// Deleting so the loop deletes the disks and then the row, rather than a 502 that leaves the VM looking whole.
func TestDeleteVirtualMachineWhoseDiskStaysIsTakenOverByTheLoop(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	provisioner := &disksLeftProvisioner{fail: true}
	f.deps.Provisioner = provisioner
	f.deps.StatusReader = fakeStatusReader{held: map[string]bool{}}
	var loop *VMDeleteSync
	f.router, _, f.sync, _, _, loop, _, _, _ = NewRouterWithSyncs(f.deps)

	if rec := f.do("DELETE", "/vms/platform-web", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(f.store.vms) != 1 || f.store.vms[0].Status != domain.VirtualMachineDeleting {
		t.Fatalf("after delete: %+v", f.store.vms)
	}
	loop.round(context.Background())
	if len(f.store.vms) != 1 {
		t.Fatal("the row went while a disk stayed")
	}
	provisioner.fail = false
	loop.round(context.Background())
	if len(f.store.vms) != 0 || len(provisioner.deletedVMs) != 3 {
		t.Fatalf("after the disk went: %+v, %d deletes", f.store.vms, len(provisioner.deletedVMs))
	}
}

// deadlineStore records the deadline its VM is marked Deleting under.
type deadlineStore struct {
	*fakeCatalogStore
	marked time.Time
}

func (s *deadlineStore) MarkVirtualMachineDeleting(ctx context.Context, projectID, vmID string) error {
	s.marked, _ = ctx.Deadline()
	return s.fakeCatalogStore.MarkVirtualMachineDeleting(ctx, projectID, vmID)
}

type deadlineProvisioner struct {
	disksLeftProvisioner
	deleted time.Time
}

func (p *deadlineProvisioner) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	p.deleted, _ = ctx.Deadline()
	return p.disksLeftProvisioner.DeleteVirtualMachine(ctx, vm)
}

// The mark has time of its own: a disk delete that took all of the request's time must not leave the VM unmarked,
// which no loop would finish.
func TestDeleteVirtualMachineMarksWithTimeOfItsOwn(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	store := &deadlineStore{fakeCatalogStore: f.store}
	provisioner := &deadlineProvisioner{disksLeftProvisioner: disksLeftProvisioner{fail: true}}
	f.deps.Store, f.deps.Provisioner = store, provisioner
	f.deps.StatusReader = fakeStatusReader{held: map[string]bool{}}
	f.router, _, f.sync, _, _, _, _, _, _ = NewRouterWithSyncs(f.deps)
	if rec := f.do("DELETE", "/vms/platform-web", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if provisioner.deleted.IsZero() || store.marked.IsZero() || store.marked.Equal(provisioner.deleted) {
		t.Fatalf("marked under the delete's deadline: delete %v, mark %v", provisioner.deleted, store.marked)
	}
}

// A VM whose disks do not go stays Deleting; after ten minutes the log says what is left, and every ten minutes
// after that, not at every round.
func TestVMDeleteSyncTellsWhatIsLeftAfterAWhile(t *testing.T) {
	start := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	now := start
	var lines []string
	l := leftoverLog{now: func() time.Time { return now }, printf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
	left := []string{"PersistentVolumeClaim platform-web-rootdisk"}
	at := func(d time.Duration, left []string) int {
		now = start.Add(d)
		l.note("platform-web", left)
		return len(lines)
	}
	if n := at(0, left) + at(9*time.Minute, left); n != 0 {
		t.Fatalf("logged before ten minutes: %v", lines)
	}
	if at(10*time.Minute, left) != 1 || !strings.Contains(lines[0], "platform-web-rootdisk") || !strings.Contains(lines[0], "platform-web") {
		t.Fatalf("at ten minutes: %v", lines)
	}
	if at(10*time.Minute+5*time.Second, left) != 1 || at(19*time.Minute, left) != 1 || at(20*time.Minute, left) != 2 {
		t.Fatalf("not every ten minutes: %v", lines)
	}
	// Gone, it is forgotten: the same VM left again starts over.
	at(21*time.Minute, nil)
	if at(22*time.Minute, left) != 2 || at(31*time.Minute, left) != 2 || at(32*time.Minute, left) != 3 {
		t.Fatalf("after it went: %v", lines)
	}
	// VMs no longer being deleted are forgotten too.
	l.keepOnly(map[string]bool{})
	if len(l.since) != 0 {
		t.Fatalf("kept %v", l.since)
	}
}
