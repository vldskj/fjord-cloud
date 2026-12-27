package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// hangs holds the calls to the cluster that are named, until the test lets them go or their time is up.
type hangs struct {
	names []string
	begun chan string
	letGo chan error
}

func hanging(names ...string) *hangs {
	return &hangs{names, make(chan string, 20), make(chan error)}
}

func (h *hangs) wait(ctx context.Context, name string) error {
	if !slices.Contains(h.names, name) {
		return nil
	}
	h.begun <- name
	select {
	case err := <-h.letGo:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// quick asks for path and fails when the answer waits for what hangs.
func (e *snapEnv) quick(t *testing.T, path string) map[string]any {
	t.Helper()
	start := time.Now()
	code, body := e.do(t, http.MethodGet, path, "")
	if took := time.Since(start); code != http.StatusOK || took > patience {
		t.Fatalf("%s: %d in %v: %v", path, code, took, body)
	}
	if one, ok := body["data"].(map[string]any); ok {
		return one
	}
	return body["data"].([]any)[0].(map[string]any)
}

// settled waits until nothing is being settled.
func settled(t *testing.T) {
	t.Helper()
	late := time.After(patience)
	settling.Range(func(key, s any) bool {
		select {
		case <-s.(*settlement).done:
		case <-late:
			t.Fatalf("still settling %v", key.(settlingKey).name)
		}
		return true
	})
}

func shortSettle(t *testing.T) {
	before := settleWait
	settleWait = 50 * time.Millisecond
	t.Cleanup(func() { settleWait = before })
}

// The old disk's deletion hangs after the volume moved onto its new one: the looks are answered, the volume has moved
// once and for all, and only its old disk goes, once the cluster lets it.
func TestAVolumeLookDoesNotWaitForADeletion(t *testing.T) {
	shortSettle(t)
	e := newSnapEnv()
	vol, snap := e.readySnapshot(t, "data-01")
	e.revert(t, vol, snap)
	h := hanging(vol + "@0")
	e.prov.reverts.hang = h.wait
	e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
	e.quick(t, "/volumes")
	<-h.begun
	for _, path := range []string{"/volumes", "/volumes/" + vol} {
		if v := e.quick(t, path); v["revertingTo"] != nil {
			t.Errorf("%s: %v", path, v)
		}
	}
	if len(h.begun) != 0 {
		t.Error("asked for again while it is under way")
	}
	// A look at everything shares what goes on, and has not ended though all its lists were answered.
	if err := e.lookAtAll(t, time.Second); err == nil || !strings.Contains(err.Error(), "still settling") || !strings.Contains(err.Error(), vol) {
		t.Errorf("a look at everything while it hangs: %v", err)
	}
	// Nothing tells when the look has begun to wait, so this gives it a moment.
	go func() { time.Sleep(500 * time.Millisecond); h.letGo <- errors.New("no connection") }()
	if err := e.lookAtAll(t, patience); err == nil || !strings.Contains(err.Error(), "old disk 0: no connection") {
		t.Errorf("a look at everything while it fails: %v", err)
	}
	settled(t)
	v, _ := e.store.GetVolume(context.Background(), "platform", vol)
	if v.DiskGeneration != 1 || v.RevertingTo != "" || len(e.prov.reverts.disksDeleted) != 0 {
		t.Fatalf("after the failure %+v %+v", v, e.prov.reverts)
	}
	// The next look finds it stale.
	e.prov.reverts.hang = nil
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, StaleDisks: []int{0}}
	e.quick(t, "/volumes")
	if got := strings.Join(e.prov.reverts.disksDeleted, ","); got != vol+"@0" {
		t.Errorf("deleted %q", got)
	}
}

// A failed revert's disk that does not go keeps no look waiting, and the disk in use stays.
func TestAFailedRevertThatCannotBeClearedKeepsTheVolume(t *testing.T) {
	shortSettle(t)
	e := newSnapEnv()
	vol, snap := e.readySnapshot(t, "data-01")
	e.revert(t, vol, snap)
	h := hanging(vol + "@1")
	e.prov.reverts.hang = h.wait
	e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertFailed, Message: "no space"}
	e.quick(t, "/volumes/"+vol)
	<-h.begun
	h.letGo <- context.DeadlineExceeded
	settled(t)
	v, _ := e.store.GetVolume(context.Background(), "platform", vol)
	if v.DiskGeneration != 0 || v.RevertError != "no space" || len(e.prov.reverts.deleted)+len(e.prov.reverts.disksDeleted) != 0 {
		t.Fatalf("%+v %+v", v, e.prov.reverts)
	}
}

// A VM's look ends at every point of a revert. What was begun goes on without it, or the next look begins again; the
// old disk goes only after the VM and the record have both left it.
func TestAVMLookDoesNotWaitForItsRevert(t *testing.T) {
	shortSettle(t)
	for _, c := range []struct {
		hangs string
		moved bool // when the call that hangs fails
	}{{"use " + testVM + "@1", false}, {"delete " + testVM + "@0", true}} {
		for _, fails := range []bool{false, true} {
			e := newSnapEnv()
			e.stoppedVM()
			snap := e.rootSnapshot(t, "root-1")
			e.ready(snap)
			e.vmRevert(t, snap)
			h := hanging(c.hangs)
			e.prov.roots.hang = h.wait
			e.snaps.roots = map[string]kubevirt.RootDiskState{testVM: {Ready: true, Revert: kubevirt.RevertSucceeded}}
			e.quick(t, "/vms")
			<-h.begun
			e.quick(t, "/vms/"+testVM)
			if len(e.prov.roots.deleted) != 0 {
				t.Errorf("%s: deleted %v before its time", c.hangs, e.prov.roots.deleted)
			}
			want := c.moved
			if fails {
				h.letGo <- errors.New("no connection")
			} else {
				h.letGo <- nil
				want = true
			}
			settled(t)
			if vm := e.vm(); (vm.RootDiskGeneration == 1) != want || (vm.RevertingTo == "") != want {
				t.Errorf("%s, fails %v: %+v", c.hangs, fails, vm)
			}
			// The next look ends it, if there is something left.
			e.prov.roots.hang = nil
			if want {
				e.snaps.roots = map[string]kubevirt.RootDiskState{testVM: {Ready: true}}
				if fails {
					e.snaps.roots = map[string]kubevirt.RootDiskState{testVM: {Ready: true, StaleDisks: []int{0}}}
				}
			}
			e.quick(t, "/vms/"+testVM)
			if vm := e.vm(); vm.RootDiskGeneration != 1 || vm.RevertingTo != "" || strings.Join(e.prov.roots.deleted, ",") != testVM+"@0" {
				t.Errorf("%s, fails %v, at last: %+v %+v", c.hangs, fails, vm, e.prov.roots)
			}
		}
	}
}

// A volume or VM that something else changes holds no look up.
func TestALookDoesNotWaitForALock(t *testing.T) {
	shortSettle(t)
	e := newSnapEnv()
	vol, snap := e.readySnapshot(t, "data-01")
	h := hanging(vol + "@1")
	e.revert(t, vol, snap)
	e.prov.reverts.hang = h.wait
	cancelled := make(chan int)
	go func() {
		code, _ := e.do(t, http.MethodDelete, "/volumes/"+vol+"/revert", "")
		cancelled <- code
	}()
	<-h.begun
	e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
	e.quick(t, "/volumes")
	h.letGo <- nil
	if code := <-cancelled; code != http.StatusNoContent {
		t.Fatalf("cancel: %d", code)
	}
	settled(t)
	// The look had read the new disk as ready; the revert was cancelled before its turn came.
	if v, _ := e.store.GetVolume(context.Background(), "platform", vol); v.DiskGeneration != 0 || v.RevertingTo != "" || len(e.prov.reverts.disksDeleted) != 0 {
		t.Fatalf("after the cancel %+v %+v", v, e.prov.reverts)
	}
}

// What could not be read is no reason to end a revert or to remove a disk.
func TestAnUnreadStateSettlesNothing(t *testing.T) {
	e := newSnapEnv()
	vol, snap := e.readySnapshot(t, "data-01")
	e.revert(t, vol, snap)
	e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded, StaleDisks: []int{0}}
	e.states[unreadableStates] = kubevirt.VolumeState{}
	for _, path := range []string{"/volumes", "/volumes/" + vol} {
		if v := e.quick(t, path); v["stateUnread"] != true || v["revertingTo"] != snap {
			t.Errorf("%s: %v", path, v)
		}
	}
	if v, _ := e.store.GetVolume(context.Background(), "platform", vol); v.DiskGeneration != 0 || v.RevertingTo != snap || len(e.prov.reverts.deleted)+len(e.prov.reverts.disksDeleted) != 0 {
		t.Errorf("volume %+v %+v", v, e.prov.reverts)
	}
}

func TestAnUnreadVMSettlesNothing(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	snap := e.rootSnapshot(t, "root-1")
	e.ready(snap)
	e.vmRevert(t, snap)
	e.snaps.roots = map[string]kubevirt.RootDiskState{testVM: {Ready: true, Revert: kubevirt.RevertSucceeded, StaleDisks: []int{0}}}
	e.snaps.rootsErr = errors.New("no connection")
	for _, path := range []string{"/vms", "/vms/" + testVM} {
		e.quick(t, path)
	}
	if vm := e.vm(); vm.RootDiskGeneration != 0 || vm.RevertingTo != snap || len(e.prov.roots.used)+len(e.prov.roots.deleted) != 0 {
		t.Errorf("VM %+v %+v", vm, e.prov.roots)
	}
}

// A panic in what goes on without the look neither ends the API nor keeps the look, the next one or the lock waiting.
func TestAPanicWhileSettlingEndsThere(t *testing.T) {
	e := newSnapEnv()
	vol, snap := e.readySnapshot(t, "data-01")
	e.revert(t, vol, snap)
	e.states[vol] = kubevirt.VolumeState{Revert: kubevirt.RevertSucceeded}
	e.prov.reverts.hang = func(context.Context, string) error { panic("broken") }
	defer func(d time.Duration) { settleWait = d }(settleWait)
	settleWait = patience
	start := time.Now()
	e.quick(t, "/volumes")
	settled(t)
	e.prov.reverts.hang = nil
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, StaleDisks: []int{0}}
	e.quick(t, "/volumes")
	if got := strings.Join(e.prov.reverts.disksDeleted, ","); got != vol+"@0" || time.Since(start) > settleWait {
		t.Errorf("deleted %q after %v", got, time.Since(start))
	}
}

// A VM made anew under the same name has the same ID. What was read of the one before says nothing about its disks,
// not even when both are being reverted onto a disk of the same number.
func TestAVMMadeAnewIsNotSettledByWhatWasReadBefore(t *testing.T) {
	for _, state := range []string{kubevirt.RevertSucceeded, kubevirt.RevertFailed} {
		e := newSnapEnv()
		e.stoppedVM()
		snap := e.rootSnapshot(t, "root-1")
		e.ready(snap)
		e.vmRevert(t, snap)
		read := e.vm()
		e.store.vms[e.store.findVM("platform", testVM)].CreatedAt = read.CreatedAt.Add(time.Second)
		locks := &vpcLocks{}
		if changed, err := settleVMRevert(t.Context(), e.store, e.prov, locks, "platform", read, kubevirt.RootDiskState{Revert: state}); changed || err != nil {
			t.Errorf("%s: settled", state)
		}
		e.store.vms[e.store.findVM("platform", testVM)].RootDiskGeneration = 2
		removeStaleRootDisks(t.Context(), e.store, e.prov, locks, "platform", read, []int{0})
		if vm := e.vm(); vm.RevertingTo != snap || len(e.prov.roots.used)+len(e.prov.roots.deleted) != 0 {
			t.Errorf("%s: %+v %+v", state, vm, e.prov.roots)
		}
	}
}

func TestALookAtEverythingThatPanicsHasFailed(t *testing.T) {
	if err := LookAndSettle(t.Context(), func(context.Context) error { panic("broken look") }); err == nil || !strings.Contains(err.Error(), "broken look") {
		t.Errorf("a panic: %v", err)
	}
	if err := LookAndSettle(t.Context(), func(context.Context) error { return nil }); err != nil {
		t.Errorf("nothing to settle: %v", err)
	}
}
