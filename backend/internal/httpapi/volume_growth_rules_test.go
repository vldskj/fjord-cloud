package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// The disks of a VM do not change on its way to another host.
func TestDisksDoNotGrowWhileTheirVMMoves(t *testing.T) {
	const project, body = "/api/v1/projects/mine/", `{"sizeGiB":2}`
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.move.State = domain.VMMoveMoving
	for _, path := range []string{"vms/mine-web/grow-root-disk", "volumes/mine-v/grow"} {
		f.want(f.send("root", "POST", project+path, body), http.StatusConflict, "VM_MOVING")
	}
	if w := f.send("root", "POST", project+"volumes/mine-free/grow", body); w.Code != http.StatusAccepted {
		t.Errorf("a volume of no VM: %d %s", w.Code, w.Body)
	}
	f.moves.fails = "moving"
	f.want(f.send("root", "POST", project+"volumes/mine-v/grow", body), http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE")
	f.moves.fails, f.moves.move.EndedAt = "", &time.Time{}
	if w := f.send("root", "POST", project+"volumes/mine-v/grow", body); w.Code != http.StatusAccepted {
		t.Errorf("once it is there: %d %s", w.Code, w.Body)
	}
}

func TestGrowingARootDiskMeansTheVMThatWasSeen(t *testing.T) {
	now := time.Date(2026, 12, 28, 3, 4, 5, 678901000, time.UTC)
	e := newRootGrowthEnv(true, madeRootDisk)
	e.store.vms[0].CreatedAt = now
	ask := func(createdAt string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		e.router.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/platform/vms/platform-web/grow-root-disk?createdAt="+url.QueryEscape(createdAt),
			bytes.NewBufferString(`{"sizeGiB":30}`)))
		return w
	}
	if w := ask("yesterday"); w.Code != http.StatusBadRequest || errorCode(t, w) != "INVALID_CREATED_AT" {
		t.Errorf("not a time: %d %s", w.Code, w.Body)
	}
	if w := ask(now.Add(-time.Microsecond).Format(time.RFC3339Nano)); w.Code != http.StatusConflict || errorCode(t, w) != "RECREATED" {
		t.Errorf("another VM: %d %s", w.Code, w.Body)
	}
	if e.store.vms[0].RootDiskBytes != 20<<30 || len(e.prov.grownRoots) != 0 {
		t.Fatal("grew the disk of the other VM")
	}
	if w := ask(now.Format(time.RFC3339Nano)); w.Code != http.StatusAccepted {
		t.Errorf("the VM that was seen: %d %s", w.Code, w.Body)
	}
}

// Whether the disk still grows is not known when a part of the VM could not be read.
func TestARootDiskThatWasNotReadDoesNotGrow(t *testing.T) {
	unread := madeRootDisk
	unread.StateUnread = true
	e := newRootGrowthEnv(true, unread)
	if code, body := e.grow(`{"sizeGiB":30}`); code != http.StatusServiceUnavailable || errCode(body) != "VM_STATUS_UNAVAILABLE" || len(e.prov.grownRoots) != 0 {
		t.Errorf("%d %v", code, body)
	}
}

// The volumes of a VM that is being deleted go free or go with it.
func TestAVolumeOfAVMBeingDeletedDoesNotGrow(t *testing.T) {
	e, path := newGrowthEnv(true)
	e.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", Status: "Deleting"}}
	e.store.volumes[0].VMID = "platform-web"
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	if code, body := e.do(t, http.MethodPost, path, `{"sizeGiB":30}`); code != http.StatusConflict || errCode(body) != "VM_DELETING" || len(e.prov.grown) != 0 {
		t.Errorf("%d %v, grown %v", code, body, e.prov.grown)
	}
}

func TestHealthSaysWhetherDisksGrow(t *testing.T) {
	for growth, want := range map[fakeGrowth]string{true: `"volumeGrowth":true`, false: `"volumeGrowth":false`} {
		w := httptest.NewRecorder()
		NewRouterWithDependencies(Dependencies{Version: "test", VolumeGrowth: growth}).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/health", nil))
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("%v: %s", growth, w.Body)
		}
	}
}

// growingFixture has a running VM with a volume, whose disks can be said to grow.
func growingFixture(t *testing.T, root bool, volumes VolumeStateReader, growth VolumeGrowthReader) moveFixture {
	reader := fakeStatusReader{statuses: map[string]string{"mine-web": "Running"},
		details: map[string]domain.VirtualMachineDetail{"mine-web": {RootDiskGrowing: root}}}
	return newMoveFixtureOn(t, Dependencies{StatusReader: reader, VolumeStateReader: volumes, VolumeGrowth: growth}, moveHost("kvm2", "", 4<<30))
}

// A VM does not set off while it runs with a disk that still grows. Turned off for the move, it reads its disks anew.
func TestAVMWithAGrowingDiskIsNotMovedWhileItRuns(t *testing.T) {
	still := fakeVolumeStates{"mine-v": {Status: kubevirt.VolumeInUse}}
	grows := fakeVolumeStates{"mine-v": {Status: kubevirt.VolumeInUse, Growing: true}}
	for name, c := range map[string]struct {
		root    bool
		volumes VolumeStateReader
		growth  VolumeGrowthReader
		body    string
		status  int
		code    string
	}{
		"the root disk":              {true, still, fakeGrowth(true), `{}`, http.StatusConflict, "VM_DISK_GROWING"},
		"a volume":                   {false, grows, fakeGrowth(true), `{}`, http.StatusConflict, "VM_DISK_GROWING"},
		"by a restart":               {true, grows, fakeGrowth(true), `{"restart":true}`, http.StatusAccepted, ""},
		"no disk":                    {false, still, fakeGrowth(true), `{}`, http.StatusAccepted, ""},
		"where disks cannot grow":    {true, grows, fakeGrowth(false), `{}`, http.StatusAccepted, ""},
		"volumes that were not read": {false, stuckVolumeStates{}, fakeGrowth(true), `{}`, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE"},
		"a volume whose size was not read": {false, fakeVolumeStates{"mine-v": {Status: kubevirt.VolumeInUse, GrowthUnread: true}}, fakeGrowth(true), `{}`,
			http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE"},
		"growth that was not read": {false, still, unreadableGrowth{}, `{}`, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func(d time.Duration) { statusReadTimeout = d }(statusReadTimeout)
			statusReadTimeout = 200 * time.Millisecond
			f := growingFixture(t, c.root, c.volumes, c.growth)
			if w := f.send("root", "POST", movePath, c.body); w.Code != c.status || c.code != "" && errorCode(t, w) != c.code {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
}

// movingStore says of one VM that it is being moved.
type movingStore struct {
	*fakeCatalogStore
	vm  string
	err error
}

func (s movingStore) VMMoving(_ context.Context, vmID string) (bool, bool, error) {
	return vmID == s.vm, false, s.err
}

// Just before the loop asks for a disk's size it looks whether the disk's VM is being moved, and then leaves it.
func TestTheGrowLoopLeavesTheDisksOfAVMThatMoves(t *testing.T) {
	volumes := []domain.Volume{{ID: "a", VMID: "web"}, {ID: "b", VMID: "db"}, {ID: "free"}}
	vms := []domain.VirtualMachine{{ID: "web"}, {ID: "db"}}
	store := movingStore{fakeCatalogStore: &fakeCatalogStore{volumes: volumes, vms: vms}, vm: "web"}
	for _, v := range volumes {
		if _, err := volumeToGrow(store)(t.Context(), v); errors.Is(err, kubevirt.ErrDiskStays) != (v.VMID == "web") || err != nil && v.VMID != "web" {
			t.Errorf("volume %s: %v", v.ID, err)
		}
	}
	for _, vm := range vms {
		if _, err := vmToGrow(store)(t.Context(), vm); errors.Is(err, kubevirt.ErrDiskStays) != (vm.ID == "web") || err != nil && vm.ID != "web" {
			t.Errorf("vm %s: %v", vm.ID, err)
		}
	}
	store.err = errors.New("no")
	if _, err := volumeToGrow(store)(t.Context(), volumes[1]); err == nil || errors.Is(err, kubevirt.ErrDiskStays) {
		t.Errorf("a move that could not be read: %v", err)
	}
	if _, err := volumeToGrow(store)(t.Context(), volumes[2]); err != nil {
		t.Errorf("a volume of no VM asks for no move: %v", err)
	}
}
