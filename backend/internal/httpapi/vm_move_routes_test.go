package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (f *fakeMoves) StartVMMove(_ context.Context, vm domain.VirtualMachine, from, chosen string, restarts bool, by string) (domain.VMMove, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.move.State != "" && f.move.EndedAt == nil {
		return domain.VMMove{}, storepkg.ErrVMMoving
	}
	f.move = domain.VMMove{ID: "move-1", VMID: vm.ID, FromHost: from, ChosenHost: chosen, RequestedBy: by, Restarts: restarts, State: domain.VMMoveWaiting}
	return f.move, nil
}

func (f *fakeMoves) StopVMMoveOf(ctx context.Context, _, reason string) (domain.VMMove, error) {
	f.mu.Lock()
	none := f.move.State == ""
	f.mu.Unlock()
	if none {
		return domain.VMMove{}, storepkg.ErrNotFound
	}
	return f.StopVMMove(ctx, "", reason)
}

func (f *fakeMoves) ListVMMoves(context.Context, time.Time) ([]domain.VMMove, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []domain.VMMove{f.move}, nil
}

func (f *fakeMoves) VMMoving(context.Context, string) (moving, restarts bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	moving = f.move.State != "" && f.move.EndedAt == nil
	return moving, moving && f.move.Restarts, f.do("moving")
}

func moveHost(name, why string, free int64) domain.Host {
	return domain.Host{Name: name, Status: domain.HostReady, WhyNoVMs: why, MemoryBytes: free + domain.HostSystemMemory, Load: &domain.HostLoad{}}
}

type moveFixture struct {
	accountTest
	moves       *fakeMoves
	provisioner *recordingProvisioner
	audit       *fakeAudit
}

func newMoveFixture(t *testing.T, status string, hosts ...domain.Host) moveFixture {
	return newMoveFixtureWith(t, fakeStatusReader{statuses: map[string]string{"mine-web": status}}, hosts...)
}

func newMoveFixtureWith(t *testing.T, reader fakeStatusReader, hosts ...domain.Host) moveFixture {
	return newMoveFixtureOn(t, Dependencies{StatusReader: reader, VolumeGrowth: fakeGrowth(true)}, hosts...)
}

// newMoveFixtureOn is on a cluster that deps read.
func newMoveFixtureOn(t *testing.T, deps Dependencies, hosts ...domain.Host) moveFixture {
	vm := domain.VirtualMachine{ID: "mine-web", ProjectID: "mine", Name: "web", Status: "Running", MemoryBytes: 2 << 30, CreatedAt: time.Unix(1000, 0).UTC()}
	f := &fakeMoves{look: domain.VMMoveLook{Running: true, Host: "kvm1", Movable: true}}
	provisioner, audit := &recordingProvisioner{}, &fakeAudit{}
	store := &fakeCatalogStore{vms: []domain.VirtualMachine{vm}, volumes: []domain.Volume{{ID: "mine-v", ProjectID: "mine", Name: "data", VMID: vm.ID}, {ID: "mine-free", ProjectID: "mine"}}}
	deps.Store, deps.Provisioner, deps.VMMoves = store, provisioner, &VMMoves{Store: f, Mover: f}
	deps.Hosts = fakeHosts{hosts: append([]domain.Host{moveHost("kvm1", "", 0)}, hosts...)}
	return moveFixture{newAccountTest(t, NewRouterWithDependencies(deps), AccountOptions{Audit: audit}), f, provisioner, audit}
}

const movePath = "/api/v1/admin/moves/mine/mine-web"

func TestMoveVM(t *testing.T) {
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.want(f.send("member", "POST", movePath, `{}`), http.StatusForbidden, "ADMIN_REQUIRED")
	f.want(f.send("member", "GET", "/api/v1/admin/moves", ""), http.StatusForbidden, "ADMIN_REQUIRED")
	f.want(f.send("member", "DELETE", movePath, ""), http.StatusForbidden, "ADMIN_REQUIRED")
	f.want(f.send("root", "DELETE", movePath, ""), http.StatusConflict, "VM_NOT_MOVING")
	f.want(f.send("root", "POST", movePath+"?createdAt=2020-01-01T00:00:00Z", `{}`), http.StatusConflict, "RECREATED")
	w := f.send("root", "POST", movePath, `{"host":"kvm2"}`)
	var made struct{ Data domain.VMMove }
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != http.StatusAccepted || made.Data.FromHost != "kvm1" || made.Data.ChosenHost != "kvm2" || made.Data.RequestedBy != "root" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.want(f.send("root", "POST", movePath, ``), http.StatusConflict, "VM_MOVING")
	f.want(f.send("root", "DELETE", movePath+"?createdAt=2020-01-01T00:00:00Z", ""), http.StatusConflict, "RECREATED")
	if f.moves.move.Stopping != "" {
		t.Error("the move of a later VM of the same ID is canceled")
	}
	if w := f.send("root", "DELETE", movePath, ""); w.Code != http.StatusAccepted || f.moves.move.Stopping != domain.VMMoveByAdmin {
		t.Errorf("cancel: %d %+v", w.Code, f.moves.move)
	}
}

func TestMoveVMRefuses(t *testing.T) {
	room := moveHost("kvm2", "", 4<<30)
	unread := domain.Host{Name: "kvm2", Status: domain.HostReady}
	for name, c := range map[string]struct {
		status string
		look   func(*domain.VMMoveLook)
		hosts  []domain.Host
		body   string
		want   int
		code   string
	}{
		"stopped":                  {"Stopped", nil, []domain.Host{room}, `{}`, 409, "VM_MOVE_NOT_RUNNING"},
		"paused":                   {"Paused", nil, []domain.Host{room}, `{}`, 409, "VM_MOVE_NOT_RUNNING"},
		"cannot move":              {"Running", func(l *domain.VMMoveLook) { l.Movable = false }, []domain.Host{room}, `{}`, 409, "VM_NOT_MOVABLE"},
		"a disk comes or goes":     {"Running", func(l *domain.VMMoveLook) { l.DisksChanging = true }, []domain.Host{room}, `{}`, 409, "VM_DISKS_CHANGING"},
		"the same, by a restart":   {"Running", func(l *domain.VMMoveLook) { l.DisksChanging = true }, []domain.Host{room}, `{"restart":true}`, 409, "VM_DISKS_CHANGING"},
		"where it is":              {"Running", nil, []domain.Host{room}, `{"host":"kvm1"}`, 400, "HOST_IS_THE_SAME"},
		"no such host":             {"Running", nil, []domain.Host{room}, `{"host":"kvm9"}`, 404, "HOST_NOT_FOUND"},
		"the only host":            {"Running", nil, nil, `{}`, 409, "HOST_UNAVAILABLE"},
		"no kvm":                   {"Running", nil, []domain.Host{moveHost("kvm2", domain.HostNoKVM, 4<<30)}, `{}`, 409, "HOST_UNAVAILABLE"},
		"chosen one has no kvm":    {"Running", nil, []domain.Host{room, moveHost("kvm3", domain.HostNoKVM, 4<<30)}, `{"host":"kvm3"}`, 409, "HOST_UNAVAILABLE"},
		"no room":                  {"Running", nil, []domain.Host{moveHost("kvm2", "", 1<<30)}, `{}`, 409, "HOST_FULL"},
		"no room on the chosen":    {"Running", nil, []domain.Host{room, moveHost("kvm3", "", 1<<30)}, `{"host":"kvm3"}`, 409, "HOST_FULL"},
		"room not known":           {"Running", nil, []domain.Host{unread}, `{}`, 202, ""},
		"room on one of the hosts": {"Running", nil, []domain.Host{moveHost("kvm3", "", 1<<30), room}, `{}`, 202, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMoveFixture(t, c.status, c.hosts...)
			if c.look != nil {
				c.look(&f.moves.look)
			}
			w := f.send("root", "POST", movePath, c.body)
			if w.Code != c.want || c.code != "" && errorCode(t, w) != c.code {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if (f.moves.move.State != "") != (c.want == 202) {
				t.Errorf("recorded: %+v", f.moves.move)
			}
		})
	}
	f := newMoveFixture(t, "Running", room)
	f.moves.fails = "look"
	f.want(f.send("root", "POST", movePath, `{}`), http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE")
}

// The log, which only admins read, says from where to where. Nothing else tells a member.
func TestMovesAreAudited(t *testing.T) {
	for body, want := range map[string]string{`{"host":"kvm2"}`: "from:kvm1 to:kvm2 how:running", `{"restart":true}`: "from:kvm1 to:any how:restart", `{"host":"hunter2"}`: ""} {
		f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
		f.send("root", "POST", movePath, body)
		if got := f.audit.take(); len(got) != 1 || got[0].Detail != want || got[0].TargetID != "mine-web" || got[0].ProjectID != "mine" {
			t.Errorf("%s: %+v, want %q", body, got, want)
		}
		f.audit.listed = []domain.AuditEntry{{Detail: want}}
		f.want(f.send("member", "GET", "/api/v1/admin/audit-logs", ""), http.StatusForbidden, "ADMIN_REQUIRED")
		for _, path := range []string{"/vms", "/vms/mine-web", "/volumes"} {
			if w := f.send("member", "GET", "/api/v1/projects/mine"+path, ""); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "kvm") {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
		}
		if w := f.send("member", "POST", "/api/v1/projects/mine/volumes/mine-v/detach", ""); strings.Contains(w.Body.String(), "kvm") {
			t.Errorf("a member reads %s", w.Body)
		}
	}
}

func TestMoveVMFromAHostThatIsGone(t *testing.T) {
	for _, status := range []string{domain.HostNoAnswer, domain.HostNotReady} {
		f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
		f.moves.look.Host = "kvm3"
		f.want(f.send("root", "POST", movePath, `{}`), http.StatusConflict, "VM_HOST_NOT_READY") // no such host any more
		f = newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30), domain.Host{Name: "kvm3", Status: status, WhyNoVMs: status})
		f.moves.look.Host = "kvm3"
		f.want(f.send("root", "POST", movePath, `{}`), http.StatusConflict, "VM_HOST_NOT_READY")
		if f.moves.move.State != "" {
			t.Errorf("recorded: %+v", f.moves.move)
		}
	}
}

// While another change of the VM is stuck, a move is refused soon and one that goes on can still be given up.
func TestMovesDoNotWaitLong(t *testing.T) {
	old := briefWait
	briefWait = 20 * time.Millisecond
	t.Cleanup(func() { briefWait = old })
	vm := domain.VirtualMachine{ID: "mine-web", ProjectID: "mine"}
	f, locks := &fakeMoves{move: domain.VMMove{State: domain.VMMoveMoving}}, &vpcLocks{}
	unlock, err := locks.lock(t.Context(), vmLock("mine", "mine-web"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	router := chi.NewRouter()
	registerVMMoveRoutes(router, vmMoveRoutes{&fakeCatalogStore{vms: []domain.VirtualMachine{vm}}, fakeStatusReader{}, nil, nil, nil, fakeHosts{}, &VMMoves{Store: f, Mover: f}, locks})
	for method, want := range map[string]int{http.MethodPost: http.StatusConflict, http.MethodDelete: http.StatusAccepted} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, movePath, nil))
		if w.Code != want || method == http.MethodPost && errorCode(t, w) != "VM_BUSY" {
			t.Errorf("%s: %d %s", method, w.Code, w.Body)
		}
	}
	if f.move.Stopping != domain.VMMoveByAdmin {
		t.Errorf("%+v", f.move)
	}
}

func TestVolumesStayPutWhileAVMMoves(t *testing.T) {
	const volumes = "/api/v1/projects/mine/volumes/"
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.move.State = domain.VMMoveMoving
	f.want(f.send("root", "POST", volumes+"mine-v/detach", ""), http.StatusConflict, "VM_MOVING")
	f.want(f.send("root", "POST", volumes+"mine-free/attach", `{"vmId":"mine-web"}`), http.StatusConflict, "VM_MOVING")
	f.moves.fails = "moving"
	f.want(f.send("root", "POST", volumes+"mine-v/detach", ""), http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE")
	f.moves.fails, f.moves.move.EndedAt = "", &time.Time{}
	if w := f.send("root", "POST", volumes+"mine-v/detach", ""); w.Code != http.StatusNoContent {
		t.Errorf("once it is there: %d %s", w.Code, w.Body)
	}
}

func TestAVolumeTellsThatItsVMMoves(t *testing.T) {
	const volumes = "/api/v1/projects/mine/volumes/"
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	told := func(id string) any {
		t.Helper()
		w := f.send("member", "GET", volumes+id, "")
		var detail struct{ Data map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || w.Code != http.StatusOK || detail.Data["id"] != id {
			t.Fatalf("%s: %d %s", id, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "kvm") {
			t.Errorf("a member is told a host: %s", w.Body)
		}
		return detail.Data["vmMoving"]
	}
	if got := told("mine-v"); got != nil {
		t.Errorf("without a move: %v", got)
	}
	f.moves.move = domain.VMMove{ID: "move-1", VMID: "mine-web", FromHost: "kvm1", State: domain.VMMoveMoving}
	for _, restarts := range []bool{false, true} {
		f.moves.move.Restarts = restarts
		if got := told("mine-v"); got != true {
			t.Errorf("restarts %v: %v", restarts, got)
		}
		if got := told("mine-free"); got != nil {
			t.Errorf("restarts %v, a volume of no VM: %v", restarts, got)
		}
	}
	f.moves.fails = "moving"
	if got := told("mine-v"); got != nil {
		t.Errorf("not known: %v", got)
	}
	f.moves.fails, f.moves.move.EndedAt = "", &time.Time{}
	if got := told("mine-v"); got != nil {
		t.Errorf("once it is there: %v", got)
	}
}

func TestNoVolumeIsMadeForAVMThatMoves(t *testing.T) {
	const volumes = "/api/v1/projects/mine/volumes"
	const body = `{"name":"new","sizeGiB":1,"vmId":"mine-web"}`
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.move.State = domain.VMMoveMoving
	f.want(f.send("root", "POST", volumes, body), http.StatusConflict, "VM_MOVING")
	if w := f.send("root", "GET", volumes, ""); strings.Contains(w.Body.String(), `"new"`) {
		t.Errorf("made all the same: %s", w.Body)
	}
	f.moves.move.EndedAt = &time.Time{}
	if w := f.send("root", "POST", volumes, body); w.Code != http.StatusCreated {
		t.Errorf("once it is there: %d %s", w.Code, w.Body)
	}
}

func TestTheISOStaysPutWhileAVMMoves(t *testing.T) {
	const cdrom = "/api/v1/projects/mine/vms/mine-web/cdrom"
	f := newMoveFixture(t, "Running", moveHost("kvm2", "", 4<<30))
	f.moves.move.State = domain.VMMoveMoving
	for _, restarts := range []bool{false, true} {
		f.moves.move.Restarts = restarts
		// The image does not exist: the move is in the way before anything is looked up or written down.
		f.want(f.send("root", "PUT", cdrom, `{"imageId":"none"}`), http.StatusConflict, "VM_MOVING")
		f.want(f.send("root", "DELETE", cdrom, ""), http.StatusConflict, "VM_MOVING")
	}
	f.moves.fails = "moving"
	f.want(f.send("root", "DELETE", cdrom, ""), http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE")
	if f.provisioner.media.tried || len(f.provisioner.media.ejected) != 0 {
		t.Errorf("changed the drive: %+v", f.provisioner.media)
	}
	f.moves.fails, f.moves.move.EndedAt = "", &time.Time{}
	f.want(f.send("root", "PUT", cdrom, `{"imageId":"none"}`), http.StatusNotFound, "IMAGE_NOT_FOUND")
	if w := f.send("root", "DELETE", cdrom, ""); w.Code != http.StatusAccepted || len(f.provisioner.media.ejected) != 1 {
		t.Errorf("once it is there: %d %s", w.Code, w.Body)
	}
}

func TestMovesTurnedOff(t *testing.T) {
	a := hostsAPI(t, fakeHosts{})
	for _, method := range []string{"POST", "DELETE"} {
		a.want(a.send("root", method, movePath, ""), http.StatusNotImplemented, "VM_MOVES_DISABLED")
	}
	a.want(a.send("root", "GET", "/api/v1/admin/moves", ""), http.StatusNotImplemented, "VM_MOVES_DISABLED")
}
