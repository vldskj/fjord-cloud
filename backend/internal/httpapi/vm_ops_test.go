package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

func (p *recordingProvisioner) ForceStopVirtualMachine(_ context.Context, vm domain.VirtualMachine) error {
	p.forceStoppedVMs = append(p.forceStoppedVMs, vm)
	return p.forceStopErr
}

func (p *recordingProvisioner) RestartVirtualMachine(_ context.Context, vm domain.VirtualMachine) error {
	p.restartedVMs = append(p.restartedVMs, vm)
	return p.restartErr
}

type fakeBootLogReader struct {
	log string
	err error
}

func (r fakeBootLogReader) BootLog(context.Context, string) (string, error) {
	return r.log, r.err
}

func opsRouter(status string, deps Dependencies) (http.Handler, *recordingProvisioner) {
	vm := domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", Status: status}
	provisioner := &recordingProvisioner{}
	deps.Version = "test"
	deps.Store = &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}
	deps.Provisioner = provisioner
	deps.StatusReader = fakeStatusReader{statuses: map[string]string{vm.ID: status}}
	return NewRouterWithDependencies(deps), provisioner
}

func TestRestartVirtualMachine(t *testing.T) {
	router, provisioner := opsRouter("Running", Dependencies{})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/restart", nil))
	if rec.Code != http.StatusAccepted || len(provisioner.restartedVMs) != 1 {
		t.Fatalf("expected 202 and one restart, got %d %#v", rec.Code, provisioner.restartedVMs)
	}

	router, provisioner = opsRouter("Stopped", Dependencies{})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/restart", nil))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_NOT_RUNNING" || len(provisioner.restartedVMs) != 0 {
		t.Fatalf("expected 409 VM_NOT_RUNNING without a restart, got %d: %s", rec.Code, rec.Body.String())
	}
}

// A second restart while the first is under way is refused with why, rather than told as one that failed.
func TestRestartDuringARestart(t *testing.T) {
	router, provisioner := opsRouter("Running", Dependencies{})
	provisioner.restartErr = fmt.Errorf("restart: %w", kubevirt.ErrVirtualMachineRestarting)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/restart", nil))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_RESTARTING" {
		t.Fatalf("expected 409 VM_RESTARTING, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBootLog(t *testing.T) {
	cases := []struct {
		name   string
		reader BootLogReader
		status int
		code   string
	}{
		{"not configured", nil, http.StatusNotImplemented, "BOOT_LOG_NOT_CONFIGURED"},
		{"no launcher pod", fakeBootLogReader{err: kubevirt.ErrBootLogUnavailable}, http.StatusConflict, "BOOT_LOG_UNAVAILABLE"},
		{"reads the log", fakeBootLogReader{log: "login as 'cirros' user."}, http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router, _ := opsRouter("Running", Dependencies{BootLogReader: tc.reader})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-web-01/console/log", nil))
			if rec.Code != tc.status {
				t.Fatalf("expected %d, got %d: %s", tc.status, rec.Code, rec.Body.String())
			}
			if tc.code != "" {
				if code := errorCode(t, rec); code != tc.code {
					t.Fatalf("expected %s, got %s", tc.code, code)
				}
				return
			}
			var body struct {
				Data struct {
					Log string `json:"log"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Data.Log == "" {
				t.Fatalf("expected the log, got %s (%v)", rec.Body.String(), err)
			}
		})
	}
}

func TestConsoleCapabilityReportsInUse(t *testing.T) {
	streamer := &recordingConsoleStreamer{inUse: true}
	router, _ := opsRouter("Running", Dependencies{ConsoleStreamer: streamer})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-web-01/console", nil))
	var body struct {
		Data struct {
			Available bool `json:"available"`
			InUse     bool `json:"inUse"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Data.InUse {
		t.Fatalf("expected inUse, got %s", rec.Body.String())
	}
}

func TestForceStopVirtualMachine(t *testing.T) {
	path := "/api/v1/projects/platform/vms/platform-web-01/force-stop"
	router, provisioner := opsRouter("Stopping", Dependencies{})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
	if rec.Code != http.StatusAccepted || len(provisioner.forceStoppedVMs) != 1 {
		t.Fatalf("expected 202 and one force stop, got %d %#v", rec.Code, provisioner.forceStoppedVMs)
	}

	router, provisioner = opsRouter("Running", Dependencies{})
	provisioner.forceStopErr = errors.New("boom")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
	if rec.Code != http.StatusBadGateway || errorCode(t, rec) != "VM_FORCE_STOP_FAILED" {
		t.Fatalf("expected 502 VM_FORCE_STOP_FAILED, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/nope/force-stop", nil))
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "VM_NOT_FOUND" {
		t.Fatalf("expected 404 VM_NOT_FOUND, got %d: %s", rec.Code, rec.Body.String())
	}
}

// stuckStart starts a VM only once it is let go.
type stuckStart struct {
	*recordingProvisioner
	started, letGo chan struct{}
}

func (p stuckStart) StartVirtualMachine(context.Context, domain.VirtualMachine) error {
	close(p.started)
	<-p.letGo
	return nil
}

func stuckStartRouter() (http.Handler, stuckStart, *fakeCatalogStore) {
	vm := domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", Status: "Running"}
	provisioner := stuckStart{&recordingProvisioner{}, make(chan struct{}), make(chan struct{})}
	store := &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}
	return NewRouterWithDependencies(Dependencies{Store: store,
		Provisioner: provisioner, StatusReader: fakeStatusReader{statuses: map[string]string{vm.ID: "Running"}}}), provisioner, store
}

// What starts and stops a VM waits for the change of it that is under way, so none acts on what is no longer so.
func TestStopsWaitForTheChangeUnderWay(t *testing.T) {
	router, provisioner, _ := stuckStartRouter()
	type answer struct {
		action string
		code   int
	}
	answers := make(chan answer, 4)
	ask := func(action string) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/"+action, nil))
		answers <- answer{action, rec.Code}
	}
	go ask("start")
	<-provisioner.started
	for _, action := range []string{"stop", "force-stop", "restart"} {
		go ask(action)
	}
	select {
	case a := <-answers:
		t.Errorf("%s did not wait: %d", a.action, a.code)
		answers <- a
	case <-time.After(100 * time.Millisecond):
	}
	close(provisioner.letGo)
	for range 4 {
		if a := <-answers; a.code != http.StatusAccepted {
			t.Errorf("%s: %d", a.action, a.code)
		}
	}
	if len(provisioner.stoppedVMs) != 1 || len(provisioner.forceStoppedVMs) != 1 || len(provisioner.restartedVMs) != 1 {
		t.Errorf("reached the cluster: %+v", provisioner.recordingProvisioner)
	}
}

// What stops a VM says that something else is under way instead of waiting on, and does nothing afterwards.
func TestStopsDoNotWaitLong(t *testing.T) {
	defer func(wait time.Duration) { briefWait = wait }(briefWait)
	briefWait = 20 * time.Millisecond
	router, provisioner, store := stuckStartRouter()
	started := make(chan struct{})
	go func() {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/start", nil))
		close(started)
	}()
	<-provisioner.started
	for _, action := range []string{"stop", "restart", "force-stop"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/"+action, nil))
		if rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_BUSY" {
			t.Errorf("%s: %d %s", action, rec.Code, rec.Body)
		}
	}
	// Of one being deleted it is what ends the delete, which holds the lock.
	store.vms[0].Status = domain.VirtualMachineDeleting
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/force-stop", nil))
	if rec.Code != http.StatusAccepted || len(provisioner.forceStoppedVMs) != 1 {
		t.Errorf("while it is deleted: %d %s, %d force stops", rec.Code, rec.Body, len(provisioner.forceStoppedVMs))
	}
	close(provisioner.letGo)
	<-started
	if len(provisioner.stoppedVMs) != 0 || len(provisioner.restartedVMs) != 0 || len(provisioner.forceStoppedVMs) != 1 {
		t.Errorf("what was refused happened later: %+v", provisioner.recordingProvisioner)
	}
}

// A force stop writes Halted and tells a move restarting the VM that its user stopped it, also when the VM's instance
// has ended: under another run strategy KubeVirt starts a new one, which Halted keeps from coming.
func TestAForceStopTellsAMoveItsUserStoppedTheVM(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", Status: "Running"}
	provisioner, moves := &recordingProvisioner{}, &fakeMoves{}
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: &fakeCatalogStore{vms: []domain.VirtualMachine{vm}},
		Provisioner: provisioner, VMMoves: &VMMoves{Store: moves},
		StatusReader: fakeStatusReader{statuses: map[string]string{vm.ID: "Stopping"},
			details: map[string]domain.VirtualMachineDetail{vm.ID: {VirtualMachine: vm, RuntimeStatus: "Stopping", VMIPhase: "Succeeded"}}}})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms/platform-web-01/force-stop", nil))
	if rec.Code != http.StatusAccepted || !slices.Contains(moves.did, "user stops") || len(provisioner.forceStoppedVMs) != 1 {
		t.Fatalf("%d, moves did %v, force stops %d", rec.Code, moves.did, len(provisioner.forceStoppedVMs))
	}
}
