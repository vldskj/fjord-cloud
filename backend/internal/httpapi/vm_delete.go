package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// VMDeleteSync finishes the deletion of VMs the cluster was still holding when it was asked for: once a VM and its
// instance are gone, its chosen address goes back to the subnet and its row is deleted. Until then it shows as
// Deleting and counts in its project, and it can be forced off.
type VMDeleteSync struct {
	store       Store
	provisioner Provisioner
	reader      StatusReader
	snapshots   SnapshotStateReader
	volumes     VolumeStateReader
	network     NetworkProvisioner
	vmLocks     *vpcLocks
	locks       *vpcLocks // of VPCs
	failures    failureLog
	leftovers   leftoverLog
	// reported, when set, is told what the loop tells failures.
	reported func(failures map[string]error)
	// timeout is how long one try at one VM may take; changeTimeout when zero.
	timeout time.Duration
	// sweepMedia, when set, clears the old ISO copies of every VM's drive; Run calls it every mediaSweepEvery, beside
	// the deletes and never holding them up.
	sweepMedia func(ctx context.Context)
	// every is how often rounds come, which a failing VM's wait grows from; now tells the time. Run sets every.
	every time.Duration
	now   func() time.Time

	// mu guards what follows, failures and leftovers, which the tries running at once share.
	mu    sync.Mutex
	tries map[string]*deleteTries
	// queue is what the last round found due and has not started yet, in the order it starts them; ctx is that
	// round's, for the tries started when others end.
	queue   []domain.VirtualMachine
	ctx     context.Context
	running sync.WaitGroup
}

// deleteTries is how the tries at deleting one VM go.
type deleteTries struct {
	running  bool
	tried    bool      // once at least, since it was first listed
	last     time.Time // when the last try started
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
	// mediaSweepEvery is how often old ISO copies are swept.
	mediaSweepEvery = time.Minute
)

func (s *VMDeleteSync) Run(ctx context.Context, every time.Duration) {
	s.mu.Lock()
	s.every = every
	s.mu.Unlock()
	if s.sweepMedia != nil {
		go s.runMediaSweep(ctx)
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
		select {
		case <-ctx.Done():
			s.settle()
			return
		case <-ticker.C:
		}
	}
}

// round lines up the VMs being deleted that are due, the ones that have failed least and then the ones tried longest
// ago first, and starts as many as may run at once; the rest start as tries end. It does not wait for them.
//
// Each round logs every VM whose last try failed, at once, however many have not been tried yet. A VM is said to fail
// no longer only when a try at it went well or it is gone; one not tried yet was never logged, so it is not taken for
// one that went well. reported is told only once the tries of the round before have all ended and every VM listed has
// been tried, so that what it is told is about all of them; so is the read-only list.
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
		// The VMs are not listed: those whose last try failed still do, as far as is known.
		for id, t := range s.tries {
			if t.err != nil {
				failures["vm "+id] = t.err
			}
		}
	}
	settled := len(s.queue) == 0
	for _, t := range s.tries {
		settled = settled && !t.running
	}
	deleting := map[string]bool{}
	var due []domain.VirtualMachine
	for _, vm := range vms {
		deleting[vm.ID] = true
		t := s.tries[vm.ID]
		if t == nil {
			t = &deleteTries{}
			s.tries[vm.ID] = t
		}
		settled = settled && t.tried
		if t.err != nil {
			failures["vm "+vm.ID] = t.err
		}
		if !t.running && !now.Before(t.next) {
			due = append(due, vm)
		}
	}
	s.failures.note(failures)
	if settled || err != nil {
		readonly.Failures(s.failures.loop, failures)
		if s.reported != nil {
			s.reported(failures)
		}
	}
	if err != nil {
		return // the VMs lined up before are left to go on
	}
	s.leftovers.keepOnly(deleting)
	for id, t := range s.tries {
		if !deleting[id] && !t.running {
			delete(s.tries, id)
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		a, b := s.tries[due[i].ID], s.tries[due[j].ID]
		if a.failures != b.failures {
			return a.failures < b.failures
		}
		return a.last.Before(b.last)
	})
	s.queue, s.ctx = due, ctx
	s.startTries()
}

// startTries starts the lined-up VMs there is room for. Of the deletesAtOnce, VMs that have failed take no more than
// all but one. s.mu is held.
func (s *VMDeleteSync) startTries() {
	running, failing := 0, 0
	for _, t := range s.tries {
		if t.running {
			running++
			if t.failures > 0 {
				failing++
			}
		}
	}
	waiting := s.queue[:0]
	for _, vm := range s.queue {
		t := s.tries[vm.ID]
		if t == nil || t.running {
			continue // gone from the list, or started meanwhile
		}
		if running == deletesAtOnce || t.failures > 0 && failing == deletesAtOnce-1 {
			waiting = append(waiting, vm)
			continue
		}
		running++
		if t.failures > 0 {
			failing++
		}
		t.running, t.last = true, s.clock()
		s.running.Add(1)
		go s.try(s.ctx, vm)
	}
	s.queue = waiting
}

// try tries once at a VM, notes how it went and makes room for the next: a failure puts its next try off, the first one
// only to the next round, each one after that twice as long as the one before, up to longestDeleteWait.
func (s *VMDeleteSync) try(ctx context.Context, vm domain.VirtualMachine) {
	defer s.running.Done()
	err := s.finish(ctx, vm)
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.startTries()
	t := s.tries[vm.ID]
	t.running, t.tried, t.err = false, true, err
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

func (s *VMDeleteSync) finish(ctx context.Context, vm domain.VirtualMachine) (err error) {
	defer crash.Into(&err, "vm delete "+vm.ID)
	timeout := s.timeout
	if timeout == 0 {
		timeout = changeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	unlock, err := s.vmLocks.lock(ctx, vmLock(vm.ProjectID, vm.ID))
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
		unlockVPC, err := s.locks.lock(ctx, vpcLock(subnet.NetworkID))
		if err != nil {
			return err
		}
		defer unlockVPC()
	}
	// Again, for what an earlier attempt left: a disk whose deletion failed, say.
	if err := s.provisioner.DeleteVirtualMachine(ctx, vm); err != nil {
		return err
	}
	left, err := vmDeleteParts{s.store, s.reader, s.network, s.provisioner, s.snapshots, s.volumes}.finish(ctx, vm)
	if err == nil {
		s.mu.Lock()
		s.leftovers.note(vm.ID, left)
		s.mu.Unlock()
	}
	return err
}

// vmDeleteParts are what finishing a VM's delete reads and changes.
type vmDeleteParts struct {
	store       Store
	reader      StatusReader
	network     NetworkProvisioner
	provisioner Provisioner
	snapshots   SnapshotStateReader
	volumes     VolumeStateReader
}

// finish deletes a VM's row and gives its chosen address back once the cluster has let the VM go, and tells what of
// it the cluster still holds: nothing once it has gone. The volumes its delete takes go first: one whose delete fails
// keeps the row, so the loop tries again.
func (p vmDeleteParts) finish(ctx context.Context, vm domain.VirtualMachine) ([]string, error) {
	left, err := p.reader.VirtualMachineLeft(ctx, vm)
	if err != nil || len(left) > 0 {
		return left, err
	}
	if err := p.deleteGoingVolumes(ctx, vm); err != nil {
		return nil, err
	}
	release := chosenAddressRelease(ctx, p.store, p.network, vm)
	if err := p.store.DeleteVirtualMachine(ctx, vm.ProjectID, vm.ID); err != nil {
		return nil, err
	}
	release()
	return nil, nil
}

// deleteGoingVolumes deletes the volumes a VM's delete was asked to take, as a volume delete would: not while a
// snapshot of one is still being taken, and only once the cluster says nothing else holds it. The VM is gone by now,
// so a VM or instance that still has the volume's disk is another one: that volume stays, without its mark, and its
// status says which VM has it. One whose state cannot be read is not deleted; the loop tries again.
func (p vmDeleteParts) deleteGoingVolumes(ctx context.Context, vm domain.VirtualMachine) error {
	going, err := p.store.ListVolumesGoingWithVM(ctx, vm.ProjectID, vm.ID)
	if err != nil || len(going) == 0 {
		return err
	}
	ids := make([]string, len(going))
	detached := make([]domain.Volume, len(going))
	for i, v := range going {
		ids[i] = v.ID
		detached[i] = v
		detached[i].VMID = "" // as it is once the VM's row goes: the state then says who else holds it
	}
	hold, err := snapshotHold(ctx, p.store, p.snapshots, vm.ProjectID, ids)
	if err != nil {
		return err
	}
	if hold != "" {
		return fmt.Errorf("volumes going with vm %s: a snapshot of one is %s", vm.ID, hold)
	}
	if p.volumes == nil {
		return fmt.Errorf("volumes going with vm %s: their state cannot be read", vm.ID)
	}
	states, err := p.volumes.VolumeStates(ctx, detached)
	if err != nil {
		return fmt.Errorf("volumes going with vm %s: read their state: %w", vm.ID, err)
	}
	for _, v := range going {
		state, ok := states[v.ID]
		if !ok {
			return fmt.Errorf("volume %s going with vm %s: its state was not read", v.ID, vm.ID)
		}
		if !deletable(state.Status) {
			log.Printf("vm %s: delete: kept volume %s (%s), which is %s: %s", vm.ID, v.ID, v.Name, state.Status, state.Message)
			if err := p.store.KeepVolumeFromVMDelete(ctx, vm.ProjectID, v.ID); err != nil {
				return err
			}
			continue
		}
		p.provisioner.VolumeDisksUnknown(ctx, v)
		err := p.store.DeleteVolumeWithVM(ctx, vm.ProjectID, v.ID, vm.ID, func(v domain.Volume) error {
			ctx, cancel := context.WithTimeout(ctx, changeTimeout)
			defer cancel()
			return p.provisioner.DeleteVolume(ctx, v)
		})
		if err != nil && !errors.Is(err, storepkg.ErrVolumeNotFound) {
			return fmt.Errorf("volume %s going with vm %s: %w", v.ID, vm.ID, err)
		}
	}
	return nil
}

// volumesGoingWithVM reads the volumes a VM's delete is to take with it from the volumes query: the IDs of those the
// person saw attached and chose. Any other one, or one no longer on the VM, refuses the delete, as what they chose from
// has changed; so does one being reverted, or one a snapshot is still being taken of. It answers when it refuses.
func volumesGoingWithVM(w http.ResponseWriter, r *http.Request, store Store, snapshots SnapshotStateReader, vm domain.VirtualMachine) ([]string, bool) {
	var ids []string
	for _, id := range strings.Split(r.URL.Query().Get("volumes"), ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	attached, err := store.ListVolumesOfVM(r.Context(), vm.ProjectID, vm.ID)
	if err != nil {
		writeVolumeError(w, 0, err)
		return nil, false
	}
	// A VM whose filling from a backup failed takes the volumes made with it, unasked: they hold nothing but this.
	if vm.RestoreState == domain.RestoreFailed {
		for _, v := range attached {
			if v.SourceBackupID == vm.SourceBackupID && v.RestoreState != "" && !slices.Contains(ids, v.ID) {
				ids = append(ids, v.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, true
	}
	var names []string
	for _, id := range ids {
		i := slices.IndexFunc(attached, func(v domain.Volume) bool { return v.ID == id })
		if i < 0 {
			writeError(w, http.StatusConflict, "VM_VOLUMES_CHANGED", "the volumes attached to the virtual machine changed; check them again")
			return nil, false
		}
		if attached[i].RevertingTo != "" {
			writeError(w, http.StatusConflict, "VOLUME_REVERTING", "volume "+attached[i].Name+" is being reverted to a snapshot; delete it once that is done")
			return nil, false
		}
		names = append(names, detailName(attached[i].Name))
	}
	if !refuseWhileSnapshotting(w, r, store, snapshots, vm.ProjectID, ids) {
		return nil, false
	}
	auditDetail(w, "volumes:"+strings.Join(names, ","))
	return ids, true
}

// refuseWhileVMDeleting answers 409 for a change to a VM being deleted, and tells whether it may go on.
func refuseWhileVMDeleting(w http.ResponseWriter, vm domain.VirtualMachine) bool {
	if vm.Status == domain.VirtualMachineDeleting {
		writeError(w, http.StatusConflict, "VM_DELETING", "the virtual machine is being deleted")
		return false
	}
	return true
}

// runMediaSweep sweeps old ISO copies every mediaSweepEvery until ctx ends; a sweep that panics is logged and the
// next one comes all the same.
func (s *VMDeleteSync) runMediaSweep(ctx context.Context) {
	ticker := time.NewTicker(mediaSweepEvery)
	defer ticker.Stop()
	for {
		if err := crash.Call("ISO copy sweep", func() error { s.sweepMedia(ctx); return nil }); err != nil {
			log.Printf("ISO copy sweep: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
