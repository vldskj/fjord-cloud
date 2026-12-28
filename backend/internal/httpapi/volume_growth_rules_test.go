package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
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

func TestHealthSaysWhetherDisksGrow(t *testing.T) {
	for growth, want := range map[fakeGrowth]string{true: `"volumeGrowth":true`, false: `"volumeGrowth":false`} {
		w := httptest.NewRecorder()
		NewRouterWithDependencies(Dependencies{Version: "test", VolumeGrowth: growth}).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/health", nil))
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("%v: %s", growth, w.Body)
		}
	}
}
