package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) MarkVirtualMachineDeleting(_ context.Context, projectID string, vmID string, volumeIDs []string) error {
	for i := range s.vms {
		if s.vms[i].ProjectID == projectID && s.vms[i].ID == vmID {
			s.vms[i].Status = domain.VirtualMachineDeleting
			if s.goingWithVM == nil {
				s.goingWithVM = map[string]string{}
			}
			for _, v := range s.volumes {
				if v.VMID == vmID {
					delete(s.goingWithVM, v.ID)
					if slices.Contains(volumeIDs, v.ID) {
						s.goingWithVM[v.ID] = vmID
					}
				}
			}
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
	loop.settle()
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
	loop.settle()
	cancel()
	unlockVPC()
	if len(f.store.vms) != 1 || len(f.np.addressCalls) != 0 {
		t.Fatalf("gone while its VPC was locked: %+v, calls %v", f.store.vms, f.np.addressCalls)
	}
	loop.round(context.Background())
	loop.settle()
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
	loop.settle()
	if len(f.store.vms) != 1 {
		t.Fatal("the row went while a disk stayed")
	}
	provisioner.fail = false
	loop.round(context.Background())
	loop.settle()
	if len(f.store.vms) != 0 || len(provisioner.deletedVMs) != 3 {
		t.Fatalf("after the disk went: %+v, %d deletes", f.store.vms, len(provisioner.deletedVMs))
	}
}

// deadlineStore records the deadline its VM is marked Deleting under.
type deadlineStore struct {
	*fakeCatalogStore
	marked time.Time
}

func (s *deadlineStore) MarkVirtualMachineDeleting(ctx context.Context, projectID, vmID string, volumeIDs []string) error {
	s.marked, _ = ctx.Deadline()
	return s.fakeCatalogStore.MarkVirtualMachineDeleting(ctx, projectID, vmID, volumeIDs)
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

// lockedStore lets the delete loop's tries at several VMs share the fake store.
type lockedStore struct {
	*fakeCatalogStore
	mu      sync.Mutex
	listErr error // what listing the VMs being deleted fails with, if it does
}

func (s *lockedStore) ListDeletingVirtualMachines(ctx context.Context) ([]domain.VirtualMachine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.fakeCatalogStore.ListDeletingVirtualMachines(ctx)
}

// isRunning says whether a try at the VM is under way.
func (s *VMDeleteSync) isRunning(vmID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tries[vmID]
	return t != nil && t.running
}

func (s *lockedStore) GetVirtualMachine(ctx context.Context, projectID, vmID string) (domain.VirtualMachine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeCatalogStore.GetVirtualMachine(ctx, projectID, vmID)
}

func (s *lockedStore) ListVolumesGoingWithVM(ctx context.Context, projectID, vmID string) ([]domain.Volume, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeCatalogStore.ListVolumesGoingWithVM(ctx, projectID, vmID)
}

func (s *lockedStore) DeleteVirtualMachine(ctx context.Context, projectID, vmID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fakeCatalogStore.DeleteVirtualMachine(ctx, projectID, vmID)
}

func (s *lockedStore) has(vmID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.vms, func(vm domain.VirtualMachine) bool { return vm.ID == vmID })
}

// stuckProvisioner's cluster does not answer the deletes of some VMs; it counts the tries at each.
type stuckProvisioner struct {
	noopProvisioner
	stuck map[string]bool
	// fail ends one try at a stuck VM for each value, or all when it is closed.
	fail  chan struct{}
	mu    sync.Mutex
	tries map[string]int
	// running is how many deletes are under way, most the most that were at once.
	running, most int
}

func (p *stuckProvisioner) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	p.mu.Lock()
	p.tries[vm.ID]++
	p.running++
	p.most = max(p.most, p.running)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.running--
		p.mu.Unlock()
	}()
	if p.stuck[vm.ID] {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.fail:
			return errors.New("no answer")
		}
	}
	return nil
}

func (p *stuckProvisioner) triesAt(vmID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tries[vmID]
}

func newStuckDeleteLoop(stuck ...string) (*VMDeleteSync, *lockedStore, *stuckProvisioner) {
	store := &lockedStore{fakeCatalogStore: &fakeCatalogStore{}}
	provisioner := &stuckProvisioner{fail: make(chan struct{}), stuck: map[string]bool{}, tries: map[string]int{}}
	for _, id := range stuck {
		provisioner.stuck[id] = true
		store.vms = append(store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", Status: domain.VirtualMachineDeleting})
	}
	loop := &VMDeleteSync{store: store, provisioner: provisioner, reader: fakeStatusReader{}, vmLocks: &vpcLocks{}, locks: &vpcLocks{},
		failures: failureLog{"vm delete sync", map[string]time.Time{}}, leftovers: leftoverLog{now: time.Now, printf: func(string, ...any) {}},
		timeout: 300 * time.Millisecond}
	return loop, store, provisioner
}

// VMs whose deletes the cluster does not answer do not hold up a VM deleted after them: it goes at the next round,
// not after a try at each of them.
func TestStuckVMDeletesDoNotHoldUpANewOne(t *testing.T) {
	stuck := []string{"platform-a", "platform-b", "platform-c", "platform-d", "platform-e", "platform-f"}
	loop, store, provisioner := newStuckDeleteLoop(stuck...)
	loop.timeout = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go loop.Run(ctx, 20*time.Millisecond)
	waitFor(t, "every stuck one has failed", func() bool {
		select {
		case provisioner.fail <- struct{}{}:
		default:
		}
		loop.mu.Lock()
		defer loop.mu.Unlock()
		return !slices.ContainsFunc(stuck, func(id string) bool { return loop.tries[id] == nil || loop.tries[id].failures == 0 })
	})
	waitFor(t, "they are tried again, all but one of the places taken", func() bool {
		provisioner.mu.Lock()
		defer provisioner.mu.Unlock()
		return provisioner.running >= deletesAtOnce-1
	})
	time.Sleep(200 * time.Millisecond) // for one more than allowed to begin

	store.mu.Lock()
	store.vms = append(store.vms, domain.VirtualMachine{ID: "platform-new", ProjectID: "platform", Status: domain.VirtualMachineDeleting})
	store.mu.Unlock()
	waitFor(t, "the new VM goes while tries at the stuck ones go on", func() bool { return !store.has("platform-new") })
}

// No more than four VMs are tried at once, however many are being deleted.
func TestVMDeleteSyncTriesFourAtOnce(t *testing.T) {
	var stuck []string
	for i := range 10 {
		stuck = append(stuck, fmt.Sprintf("platform-%d", i))
	}
	loop, _, provisioner := newStuckDeleteLoop(stuck...)
	loop.timeout = time.Hour
	for range 5 {
		loop.round(context.Background())
		time.Sleep(10 * time.Millisecond) // for one more than allowed to begin
	}
	waitFor(t, "four at once", func() bool {
		provisioner.mu.Lock()
		defer provisioner.mu.Unlock()
		return provisioner.running >= 4
	})
	close(provisioner.fail) // and the others follow
	loop.settle()
	provisioner.mu.Lock()
	defer provisioner.mu.Unlock()
	if provisioner.most != 4 {
		t.Fatalf("%d at once", provisioner.most)
	}
}

// A VM that keeps failing is tried again at the next round once, then ever less often: each failure after the first
// doubles the wait, up to five minutes.
func TestVMDeleteSyncTriesAFailingVMLessOften(t *testing.T) {
	loop, _, provisioner := newStuckDeleteLoop("platform-a")
	loop.timeout = time.Millisecond
	now := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	loop.now = func() time.Time { return now }
	loop.every = 5 * time.Second
	var triedAt []time.Duration
	for at := time.Duration(0); at < 20*time.Minute; at += 5 * time.Second {
		now = time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC).Add(at)
		before := provisioner.triesAt("platform-a")
		loop.round(context.Background())
		loop.settle()
		if provisioner.triesAt("platform-a") > before {
			triedAt = append(triedAt, at)
		}
	}
	want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 620 * time.Second, 920 * time.Second}
	if !slices.Equal(triedAt, want) {
		t.Fatalf("tried at %v, want %v", triedAt, want)
	}
}

// VMs the cluster keeps, which are not failures, do not keep the VMs listed after them from being tried.
func TestVMsTheClusterKeepsDoNotHoldUpTheOthers(t *testing.T) {
	kept := []string{"platform-a", "platform-b", "platform-c", "platform-d", "platform-e"}
	loop, store, _ := newStuckDeleteLoop()
	held := map[string]bool{}
	for _, id := range append(kept, "platform-z") {
		held[id] = id != "platform-z"
		store.vms = append(store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", Status: domain.VirtualMachineDeleting})
	}
	loop.reader = fakeStatusReader{held: held}
	for range 3 {
		loop.round(context.Background())
		loop.settle()
	}
	if store.has("platform-z") {
		t.Fatal("the VM after the ones the cluster keeps was never tried")
	}
}

// Sixty VMs deleted at once are all tried in one round, each once: a try that ends makes room for the next at once.
func TestVMDeleteSyncTriesEveryDueVMInOneRound(t *testing.T) {
	loop, store, provisioner := newStuckDeleteLoop()
	for i := range 60 {
		store.vms = append(store.vms, domain.VirtualMachine{ID: fmt.Sprintf("platform-%d", i), ProjectID: "platform", Status: domain.VirtualMachineDeleting})
	}
	loop.reader = fakeStatusReader{held: map[string]bool{"platform-0": true}} // one stays, to be tried again next round
	loop.round(context.Background())
	loop.settle()
	for i := range 60 {
		if n := provisioner.triesAt(fmt.Sprintf("platform-%d", i)); n != 1 {
			t.Fatalf("platform-%d tried %d times", i, n)
		}
	}
	if provisioner.most > 4 {
		t.Fatalf("%d at once", provisioner.most)
	}
}

// The loop says how its VMs went only once every VM it lists has been tried and no try is under way, so what it says
// is about all of them: a VM not tried yet is not taken for one that went well.
func TestVMDeleteSyncTellsHowItWentOnceEveryVMWasTried(t *testing.T) {
	var lines []string
	loop, store, _ := newStuckDeleteLoop("platform-a")
	loop.failures = failureLog{"vm delete sync", map[string]time.Time{}}
	loop.reported = func(failures map[string]error) { lines = append(lines, fmt.Sprint(len(failures))) }
	loop.timeout = 50 * time.Millisecond
	loop.round(context.Background()) // platform-a starts
	loop.round(context.Background()) // it is still under way
	if len(lines) != 0 {
		t.Fatalf("told while a try was under way: %v", lines)
	}
	loop.settle()
	store.mu.Lock()
	store.vms = append(store.vms, domain.VirtualMachine{ID: "platform-new", ProjectID: "platform", Status: domain.VirtualMachineDeleting})
	store.mu.Unlock()
	loop.round(context.Background()) // platform-new has not been tried
	if len(lines) != 0 {
		t.Fatalf("told before platform-new was tried: %v", lines)
	}
	loop.settle()
	loop.round(context.Background())
	if !slices.Equal(lines, []string{"1"}) {
		t.Fatalf("told %v, want once, with platform-a failing", lines)
	}
}

// A VM whose try failed is logged at the next round, however many VMs have not been tried yet; and it is said to fail
// no longer only once a try at it went well or it is gone, never because the cluster could not be listed.
func TestVMDeleteSyncLogsAFailureAtOnce(t *testing.T) {
	logged := collectLog(t)
	stuck := []string{"platform-a", "platform-b", "platform-c", "platform-d", "platform-e", "platform-f", "platform-g", "platform-h"}
	loop, store, provisioner := newStuckDeleteLoop(stuck...)
	loop.timeout = 50 * time.Millisecond
	loop.round(context.Background())
	for provisioner.triesAt("platform-a") == 0 || loop.isRunning("platform-a") {
		time.Sleep(5 * time.Millisecond)
	}
	loop.round(context.Background()) // others have not been tried yet
	if !strings.Contains(logged.String(), "vm platform-a:") {
		t.Fatalf("platform-a's failure waits for the others: %q", logged.String())
	}
	loop.settle()
	store.mu.Lock()
	store.listErr = errors.New("database down")
	store.mu.Unlock()
	loop.round(context.Background())
	if strings.Contains(logged.String(), "no longer fails") {
		t.Fatalf("a list that failed was taken for VMs that went well: %q", logged.String())
	}
	store.mu.Lock()
	store.listErr = nil
	store.mu.Unlock()
	provisioner.mu.Lock()
	delete(provisioner.stuck, "platform-a")
	provisioner.mu.Unlock()
	loop.now = func() time.Time { return time.Now().Add(time.Hour) } // every VM is due again
	loop.round(context.Background())
	loop.settle()
	loop.round(context.Background())
	if !strings.Contains(logged.String(), "vm platform-a: no longer fails") || strings.Contains(logged.String(), "vm platform-b: no longer fails") {
		t.Fatalf("logged %q", logged.String())
	}
}
