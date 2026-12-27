package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func TestDeleteMeansTheOneThatWasSeen(t *testing.T) {
	now := time.Date(2026, 12, 27, 3, 4, 5, 678901000, time.UTC)
	newRouter := func() (http.Handler, *recordingProvisioner) {
		p := &recordingProvisioner{}
		return NewRouterWithProvisioner("test", &fakeCatalogStore{
			vms: []domain.VirtualMachine{{ID: "p-vm", ProjectID: "p", Name: "vm", CreatedAt: now}},
			images: []domain.Image{{ID: "p-i", ProjectID: "p", Name: "i", Status: "Ready", Scope: "project", CreatedAt: now},
				{ID: "public-i", Name: "i", Status: "Ready", Scope: "public", CreatedAt: now}},
			networks: []domain.Network{{ID: "p-n", ProjectID: "p", Name: "n", CreatedAt: now}, {ID: "p-m", ProjectID: "p", Name: "m", CreatedAt: now}},
			subnets:  []domain.Subnet{{ID: "p-m-s", ProjectID: "p", NetworkID: "p-m", Name: "s", Type: "private", CreatedAt: now}},
		}, p), p
	}
	for _, path := range []string{"/projects/p/vms/p-vm", "/projects/p/images/p-i", "/admin/images/public-i", "/projects/p/networks/p-n", "/projects/p/networks/p-m/subnets/p-m-s"} {
		router, p := newRouter()
		remove := func(createdAt string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			query := ""
			if createdAt != "" {
				query = "?createdAt=" + url.QueryEscape(createdAt)
			}
			router.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1"+path+query, nil))
			return w
		}
		if w := remove("yesterday"); w.Code != 400 || errorCode(t, w) != "INVALID_CREATED_AT" {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		// Twice: the one there is stays.
		for range 2 {
			if w := remove(now.Add(-time.Microsecond).Format(time.RFC3339Nano)); w.Code != 409 || errorCode(t, w) != "RECREATED" {
				t.Errorf("%s: %d %s", path, w.Code, w.Body)
			}
		}
		if len(p.deletedVMs) != 0 {
			t.Errorf("deleted %v", p.deletedVMs)
		}
		if w := remove(now.In(time.FixedZone("", 9*3600)).Format(time.RFC3339Nano)); w.Code != 204 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
		// An older console does not say which.
		router, _ = newRouter()
		if w := remove(""); w.Code != 204 {
			t.Errorf("%s without a time: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestPowerMeansTheVMThatWasSeen(t *testing.T) {
	now := time.Date(2026, 12, 27, 3, 4, 5, 678901000, time.UTC)
	for _, action := range []string{"start", "stop", "force-stop", "restart"} {
		p := &recordingProvisioner{}
		router := NewRouterWithDependencies(Dependencies{
			Version:      "test",
			Store:        &fakeCatalogStore{vms: []domain.VirtualMachine{{ID: "p-vm", ProjectID: "p", Name: "vm", CreatedAt: now}}},
			Provisioner:  p,
			StatusReader: fakeStatusReader{statuses: map[string]string{"p-vm": "Running"}},
		})
		ask := func(createdAt string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/p/vms/p-vm/"+action+createdAt, nil))
			return w
		}
		done := func() int {
			return len(p.startedVMs) + len(p.stoppedVMs) + len(p.forceStoppedVMs) + len(p.restartedVMs)
		}
		if w := ask("?createdAt=yesterday"); w.Code != 400 || errorCode(t, w) != "INVALID_CREATED_AT" {
			t.Errorf("%s: %d %s", action, w.Code, w.Body)
		}
		if w := ask("?createdAt=" + now.Add(-time.Microsecond).Format(time.RFC3339Nano)); w.Code != 409 || errorCode(t, w) != "RECREATED" {
			t.Errorf("%s: %d %s", action, w.Code, w.Body)
		}
		if done() != 0 {
			t.Errorf("%s reached the other VM", action)
		}
		for i, createdAt := range []string{"?createdAt=" + now.Format(time.RFC3339Nano), ""} { // an older console does not say which
			if w := ask(createdAt); w.Code != 202 || done() != i+1 {
				t.Errorf("%s %q: %d %s", action, createdAt, w.Code, w.Body)
			}
		}
	}
}

func TestChangesMeanTheVMThatWasSeen(t *testing.T) {
	now := time.Date(2026, 12, 27, 3, 4, 5, 678901000, time.UTC)
	seen := func(param string, at time.Time) string {
		return "?" + param + "=" + url.QueryEscape(at.Format(time.RFC3339Nano))
	}
	for _, c := range []struct {
		name, method, path, param, body string
		status                          int
		prepare                         func(*snapEnv)
	}{
		{"eject", "DELETE", "/vms/" + testVM + "/cdroms/0", "createdAt", "", 204, func(e *snapEnv) { e.isoVM() }},
		{"revert", "POST", "/vms/" + testVM + "/revert", "createdAt", `{"snapshotId":"s"}`, 202, func(e *snapEnv) {
			e.store.snapshots = []domain.Snapshot{{ID: "s", ProjectID: "platform", Name: "s", Source: domain.SnapshotSourceRootDisk, VMID: testVM}}
			e.ready("s")
		}},
		{"cancel revert", "DELETE", "/vms/" + testVM + "/revert", "createdAt", "", 204, func(e *snapEnv) {
			e.store.vms[0].RevertingTo, e.store.vms[0].RevertDisk = "s", 1
		}},
		{"root disk snapshot", "POST", "/snapshots", "vmCreatedAt", `{"name":"s","vmId":"` + testVM + `"}`, 201, nil},
		{"image", "POST", "/images", "vmCreatedAt", `{"name":"web-base","osType":"linux","source":"vm","vmId":"` + testVM + `"}`, 201, nil},
		{"new volume", "POST", "/volumes", "vmCreatedAt", `{"name":"v","sizeGiB":1,"vmId":"` + testVM + `"}`, 201, nil},
		{"attach volume", "POST", "/volumes/platform-v-1/attach", "vmCreatedAt", `{"vmId":"` + testVM + `"}`, 204, func(e *snapEnv) {
			e.store.volumes = []domain.Volume{{ID: "platform-v-1", ProjectID: "platform", Name: "v"}}
			e.states["platform-v-1"] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSnapEnv()
			e.store.vms[0].CreatedAt = now
			e.snaps.halted[testVM] = true
			if c.prepare != nil {
				c.prepare(e)
			}
			vm, volumes, snapshots := e.vm(), len(e.store.volumes), len(e.store.snapshots)
			if code, body := e.do(t, c.method, c.path+"?"+c.param+"=yesterday", c.body); code != 400 || errCode(body) != "INVALID_CREATED_AT" {
				t.Errorf("not a time: %d %v", code, body)
			}
			if code, body := e.do(t, c.method, c.path+seen(c.param, now.Add(-time.Microsecond)), c.body); code != 409 || errCode(body) != "RECREATED" {
				t.Errorf("another VM: %d %v", code, body)
			}
			if got := e.vm(); !reflect.DeepEqual(got, vm) || len(e.store.volumes) != volumes || len(e.store.snapshots) != snapshots {
				t.Errorf("a refused request changed something: %+v", got)
			}
			if code, body := e.do(t, c.method, c.path+seen(c.param, now), c.body); code != c.status {
				t.Errorf("the same VM: %d %v", code, body)
			}
		})
	}

	f := newFloatingIPFixture(t, nil)
	f.store.vms[0].CreatedAt = now
	for _, c := range []struct{ path, param, body string }{
		{"/vms/platform-vm/security-groups", "createdAt", `{"securityGroupIds":["sg-web"]}`},
		{"/floating-ips/fip-1/target", "vmCreatedAt", `{"type":"vm","id":"platform-vm"}`},
	} {
		calls := len(f.provisioner.vmGroups) + len(f.provisioner.floatingIPCalls)
		f.expect("PUT", c.path+"?"+c.param+"=yesterday", c.body, 400, "INVALID_CREATED_AT")
		f.expect("PUT", c.path+seen(c.param, now.Add(-time.Microsecond)), c.body, 409, "RECREATED")
		if len(f.provisioner.vmGroups)+len(f.provisioner.floatingIPCalls) != calls {
			t.Errorf("%s: a refused request reached the cluster", c.path)
		}
		f.expect("PUT", c.path+seen(c.param, now), c.body, 200, "")
	}
}

// remadeVMStore has the VM made again after it was read for the first time.
type remadeVMStore struct {
	Store
	reads int
}

func (s *remadeVMStore) GetVirtualMachine(ctx context.Context, projectID, id string) (domain.VirtualMachine, error) {
	vm, err := s.Store.GetVirtualMachine(ctx, projectID, id)
	if s.reads++; s.reads > 1 {
		vm.CreatedAt = vm.CreatedAt.Add(time.Second)
	}
	return vm, err
}

func TestAVMMadeAgainWhileARequestWaits(t *testing.T) {
	now := time.Date(2026, 12, 27, 3, 4, 5, 678901000, time.UTC)
	at := url.QueryEscape(now.Format(time.RFC3339Nano))
	f := newFloatingIPFixture(t, func(d *Dependencies) { d.Store = &remadeVMStore{Store: d.Store} })
	f.store.vms[0].CreatedAt = now
	f.expect("PUT", "/vms/platform-vm/security-groups?createdAt="+at, `{"securityGroupIds":["sg-web"]}`, 409, "RECREATED")
	if len(f.provisioner.vmGroups) != 0 {
		t.Errorf("the new VM got the groups: %v", f.provisioner.vmGroups)
	}

	e := newSnapEnv()
	e.store.vms[0].CreatedAt = now
	w := httptest.NewRecorder()
	NewRouterWithDependencies(Dependencies{Version: "test", Store: &remadeVMStore{Store: e.store}, Provisioner: e.prov}).ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/platform/volumes?vmCreatedAt="+at, strings.NewReader(`{"name":"v","sizeGiB":1,"vmId":"`+testVM+`"}`)))
	if w.Code != 409 || errorCode(t, w) != "VOLUME_VM_RECREATED" || len(e.store.volumes) != 1 || e.store.volumes[0].VMID != "" {
		t.Errorf("%d %s %+v", w.Code, w.Body, e.store.volumes)
	}
}

type failingVMStore struct {
	*fakeCatalogStore
	err error
}

func (s failingVMStore) GetVirtualMachine(context.Context, string, string) (domain.VirtualMachine, error) {
	return domain.VirtualMachine{}, s.err
}

// The console takes a 404 to mean that the VM is gone for good.
func TestAVMThatCannotBeReadIsNotGone(t *testing.T) {
	for err, status := range map[error]int{storepkg.ErrNotFound: 404, errors.New("the database is away"): 500} {
		router := NewRouterWithProvisioner("test", failingVMStore{&fakeCatalogStore{}, err}, &recordingProvisioner{})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/projects/p/vms/p-vm", nil))
		if w.Code != status {
			t.Errorf("%v: %d %s", err, w.Code, w.Body)
		}
	}
}
