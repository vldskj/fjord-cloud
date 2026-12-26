package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMDeleteSync finishes the deletion of VMs the cluster was still holding when it was asked for: once a VM and its
// instance are gone, its chosen address goes back to the subnet and its row is deleted. Until then it shows as
// Deleting and counts in its project, and it can be forced off.
type VMDeleteSync struct {
	store       Store
	provisioner Provisioner
	reader      StatusReader
	network     NetworkProvisioner
	vmLocks     *vpcLocks
	locks       *vpcLocks // of VPCs
	failures    failureLog
	leftovers   leftoverLog
	// timeout is how long one try at one VM may take; changeTimeout when zero.
	timeout time.Duration
	// every is how often rounds come, which a failing VM's wait grows from; now tells the time. Run sets every.
	every time.Duration
	now   func() time.Time

	// mu guards tries, failures and leftovers, which the tries running at once share.
	mu      sync.Mutex
	tries   map[string]*deleteTries
	running sync.WaitGroup
}

// deleteTries is how the tries at deleting one VM go.
type deleteTries struct {
	running  bool
	failures int       // in a row
	err      error     // of the last try, while it fails
	next     time.Time // before which it is not tried again
}

const (
	// deletesAtOnce is how many VMs are tried at once. One of them is kept for VMs not tried yet or not failing,
	// so VMs whose deletes keep failing do not hold up one deleted after them.
	deletesAtOnce = 4
	// longestDeleteWait is the longest a VM whose delete keeps failing waits between tries.
	longestDeleteWait = 5 * time.Minute
)

func (s *VMDeleteSync) Run(ctx context.Context, every time.Duration) {
	s.mu.Lock()
	s.every = every
	s.mu.Unlock()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.round(ctx)
		select {
		case <-ctx.Done():
			s.settle()
			return
		case <-ticker.C:
		}
	}
}

// round starts tries at the VMs being deleted that are due, as many as may run at once, the ones that have failed
// least first, and does not wait for them.
func (s *VMDeleteSync) round(ctx context.Context) {
	vms, err := s.store.ListDeletingVirtualMachines(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tries == nil {
		s.tries = map[string]*deleteTries{}
	}
	now := s.clock()
	failures := map[string]error{}
	if err != nil {
		failures["list"] = err
	}
	deleting := map[string]bool{}
	var due []domain.VirtualMachine
	running, failingRunning := 0, 0
	for _, t := range s.tries {
		if t.running {
			running++
			if t.failures > 0 {
				failingRunning++
			}
		}
	}
	for _, vm := range vms {
		deleting[vm.ID] = true
		t := s.tries[vm.ID]
		if t == nil {
			t = &deleteTries{}
			s.tries[vm.ID] = t
		}
		if t.err != nil {
			failures["vm "+vm.ID] = t.err
		}
		if !t.running && !now.Before(t.next) {
			due = append(due, vm)
		}
	}
	sort.SliceStable(due, func(i, j int) bool { return s.tries[due[i].ID].failures < s.tries[due[j].ID].failures })
	for _, vm := range due {
		t := s.tries[vm.ID]
		if running == deletesAtOnce || t.failures > 0 && failingRunning == deletesAtOnce-1 {
			continue
		}
		running++
		if t.failures > 0 {
			failingRunning++
		}
		t.running = true
		s.running.Add(1)
		go s.try(ctx, vm)
	}
	s.failures.log(failures)
	if err == nil {
		s.leftovers.keepOnly(deleting)
		for id, t := range s.tries {
			if !deleting[id] && !t.running {
				delete(s.tries, id)
			}
		}
	}
}

// try tries once at a VM and notes how it went: a failure puts its next try off, the first one only to the next
// round, each one after that twice as long as the one before, up to longestDeleteWait.
func (s *VMDeleteSync) try(ctx context.Context, vm domain.VirtualMachine) {
	defer s.running.Done()
	err := s.finish(ctx, vm)
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.tries[vm.ID]
	t.running, t.err = false, err
	if err == nil {
		t.failures, t.next = 0, time.Time{}
		return
	}
	t.failures++
	wait := time.Duration(0)
	if t.failures > 1 {
		wait = longestDeleteWait
		if shift := t.failures - 2; shift < 16 {
			wait = min(s.every<<shift, longestDeleteWait)
		}
	}
	t.next = s.clock().Add(wait)
}

func (s *VMDeleteSync) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// leftoverLog tells, for a VM the cluster holds on to, what of it is left: once it has been left for leftoverAfter,
// and again every leftoverAfter while it is. A disk that does not go keeps its VM Deleting with nothing else to say so.
type leftoverLog struct {
	now    func() time.Time
	printf func(format string, args ...any)
	// since is when each VM was first seen left, by this API; told is when that was last logged.
	since, told map[string]time.Time
}

const leftoverAfter = 10 * time.Minute

// note takes what is left of a VM; nothing means it is gone.
func (l *leftoverLog) note(vmID string, left []string) {
	if len(left) == 0 {
		delete(l.since, vmID)
		delete(l.told, vmID)
		return
	}
	if l.since == nil {
		l.since, l.told = map[string]time.Time{}, map[string]time.Time{}
	}
	now := l.now()
	since, ok := l.since[vmID]
	if !ok {
		l.since[vmID] = now
		return
	}
	if now.Sub(since) < leftoverAfter || now.Sub(l.told[vmID]) < leftoverAfter {
		return
	}
	l.told[vmID] = now
	l.printf("vm delete: %s is still held after %s: %s", vmID, now.Sub(since).Round(time.Minute), strings.Join(left, ", "))
}

// keepOnly forgets the VMs no longer being deleted.
func (l *leftoverLog) keepOnly(deleting map[string]bool) {
	for id := range l.since {
		if !deleting[id] {
			delete(l.since, id)
			delete(l.told, id)
		}
	}
}

// settle waits for the tries rounds started.
func (s *VMDeleteSync) settle() {
	s.running.Wait()
}

func (s *VMDeleteSync) finish(ctx context.Context, vm domain.VirtualMachine) error {
	timeout := s.timeout
	if timeout == 0 {
		timeout = changeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	unlock, err := s.vmLocks.lock(ctx, "vm/"+vm.ID)
	if err != nil {
		return err
	}
	defer unlock()
	vm, err = s.store.GetVirtualMachine(ctx, vm.ProjectID, vm.ID)
	if errors.Is(err, storepkg.ErrNotFound) || err == nil && vm.Status != domain.VirtualMachineDeleting {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	// The VPC's lock after the VM's, as the delete takes them: a VM made meanwhile may ask for the address given back.
	if vm.SubnetID != "" {
		subnet, err := s.store.GetSubnet(ctx, vm.ProjectID, vm.SubnetID)
		if err != nil {
			return err
		}
		unlockVPC, err := s.locks.lock(ctx, subnet.NetworkID)
		if err != nil {
			return err
		}
		defer unlockVPC()
	}
	// Again, for what an earlier attempt left: a disk whose deletion failed, say.
	if err := s.provisioner.DeleteVirtualMachine(ctx, vm); err != nil {
		return err
	}
	left, err := finishVMDelete(ctx, s.store, s.reader, s.network, vm)
	if err == nil {
		s.mu.Lock()
		s.leftovers.note(vm.ID, left)
		s.mu.Unlock()
	}
	return err
}

// finishVMDelete deletes a VM's row and gives its chosen address back once the cluster has let the VM go, and tells
// what of it the cluster still holds: nothing once it has gone.
func finishVMDelete(ctx context.Context, store Store, reader StatusReader, network NetworkProvisioner, vm domain.VirtualMachine) ([]string, error) {
	left, err := reader.VirtualMachineLeft(ctx, vm)
	if err != nil || len(left) > 0 {
		return left, err
	}
	release := chosenAddressRelease(ctx, store, network, vm)
	if err := store.DeleteVirtualMachine(ctx, vm.ProjectID, vm.ID); err != nil {
		return nil, err
	}
	release()
	return nil, nil
}

// refuseWhileVMDeleting answers 409 for a change to a VM being deleted, and tells whether it may go on.
func refuseWhileVMDeleting(w http.ResponseWriter, vm domain.VirtualMachine) bool {
	if vm.Status == domain.VirtualMachineDeleting {
		writeError(w, http.StatusConflict, "VM_DELETING", "the virtual machine is being deleted")
		return false
	}
	return true
}
