package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func screenRouter(status string, streamer *recordingConsoleStreamer) http.Handler {
	vm := domain.VirtualMachine{ID: "platform-portal-02", ProjectID: "platform", Name: "portal-02", ImageID: "platform-cirros", MachineTypeID: "small", Status: status}
	return NewRouterWithProvisionerStatusReaderAndConsoleStreamer("test", &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}, noopProvisioner{},
		fakeStatusReader{details: map[string]domain.VirtualMachineDetail{
			"platform-portal-02": {VirtualMachine: vm, RuntimeStatus: status, ConsoleAvailable: status == "Running"},
		}}, streamer)
}

func TestScreenRefusedWhileStopped(t *testing.T) {
	streamer := &recordingConsoleStreamer{}
	rec := httptest.NewRecorder()
	screenRouter("Stopped", streamer).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-portal-02/vnc", nil))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "VM_CONSOLE_UNAVAILABLE" || streamer.screenCalled {
		t.Fatalf("%d %s called=%t", rec.Code, rec.Body.String(), streamer.screenCalled)
	}
}

func TestScreenStreams(t *testing.T) {
	streamer := &recordingConsoleStreamer{}
	rec := httptest.NewRecorder()
	screenRouter("Running", streamer).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-portal-02/vnc", nil))
	if rec.Code != http.StatusNoContent || !streamer.screenCalled || streamer.called || streamer.vmID != "platform-portal-02" {
		t.Fatalf("%d screen=%t serial=%t vm=%q", rec.Code, streamer.screenCalled, streamer.called, streamer.vmID)
	}
}

func TestConsoleStatusReportsScreenInUse(t *testing.T) {
	streamer := &recordingConsoleStreamer{screenInUse: true}
	rec := httptest.NewRecorder()
	screenRouter("Running", streamer).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-portal-02/console", nil))
	var body struct {
		Data struct {
			InUse       bool `json:"inUse"`
			ScreenInUse bool `json:"screenInUse"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.Data.ScreenInUse || body.Data.InUse {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// A stopping VM's guest still runs, and a guest that does not shut down is watched from its console; a paused one
// takes no input and shows nothing new.
func TestConsoleOpenWhileStoppingNotWhilePaused(t *testing.T) {
	for status, want := range map[string]int{"Stopping": http.StatusNoContent, "Paused": http.StatusConflict} {
		streamer := &recordingConsoleStreamer{}
		vm := domain.VirtualMachine{ID: "platform-portal-02", ProjectID: "platform", Name: "portal-02", ImageID: "platform-cirros", MachineTypeID: "small", Status: status}
		router := NewRouterWithProvisionerStatusReaderAndConsoleStreamer("test", &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}, noopProvisioner{},
			fakeStatusReader{details: map[string]domain.VirtualMachineDetail{
				"platform-portal-02": {VirtualMachine: vm, RuntimeStatus: status, VMIPhase: "Running", ConsoleAvailable: status == "Stopping"},
			}}, streamer)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-portal-02/vnc", nil))
		if rec.Code != want {
			t.Errorf("%s: screen %d %s, want %d", status, rec.Code, rec.Body.String(), want)
		}
	}
}

// A VM stopped before its instance booted is Stopping too, but KubeVirt has no console for it yet.
func TestConsoleClosedWhileStoppingBeforeBoot(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-portal-02", ProjectID: "platform", Name: "portal-02", ImageID: "platform-cirros", MachineTypeID: "small", Status: "Stopping"}
	router := NewRouterWithProvisionerStatusReaderAndConsoleStreamer("test", &fakeCatalogStore{vms: []domain.VirtualMachine{vm}}, noopProvisioner{},
		fakeStatusReader{details: map[string]domain.VirtualMachineDetail{
			"platform-portal-02": {VirtualMachine: vm, RuntimeStatus: "Stopping", VMIPhase: "Scheduling", ConsoleAvailable: true},
		}}, &recordingConsoleStreamer{})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform/vms/platform-portal-02/vnc", nil))
	if rec.Code != http.StatusConflict {
		t.Errorf("screen of a VM stopped before boot: %d %s, want 409", rec.Code, rec.Body.String())
	}
}
