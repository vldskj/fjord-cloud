package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type fakeHosts struct {
	hosts         []domain.Host
	vms           []domain.HostVM
	err, vmsError error
}

func (f fakeHosts) Hosts(context.Context) ([]domain.Host, error) { return f.hosts, f.err }
func (f fakeHosts) HostVMs(context.Context, string) ([]domain.HostVM, error) {
	return append([]domain.HostVM(nil), f.vms...), f.vmsError
}

func hostsAPI(t *testing.T, hosts HostReader) accountTest {
	store := &fakeCatalogStore{vms: []domain.VirtualMachine{{ID: "data-web", ProjectID: "data", Name: "web"}}}
	return newAccountTest(t, NewRouterWithDependencies(Dependencies{Version: "test", Store: store, StatusReader: noopStatusReader{}, Hosts: hosts}), AccountOptions{})
}

func TestHosts(t *testing.T) {
	works := domain.Host{Name: "kvm1", Status: domain.HostReady, MemoryBytes: 8 << 30, Load: &domain.HostLoad{VMs: 1, VCPUs: 2, MemoryBytes: 2 << 30}}
	off := domain.Host{Name: "kvm2", Status: domain.HostNoAnswer, WhyNoVMs: domain.HostNoAnswer, MemoryBytes: 8 << 30}
	fake := fakeHosts{hosts: []domain.Host{works, off}, vms: []domain.HostVM{{ID: "data-web", Name: "data-web", Status: "Running"}, {ID: "gone", Name: "gone", Status: "Running"}}}
	a := hostsAPI(t, fake)

	var list struct{ Data []hostAnswer }
	w := a.send("root", "GET", "/api/v1/admin/hosts", "")
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Data) != 2 || list.Data[0].FreeMemoryBytes != 5<<30 || list.Data[1].FreeMemoryBytes != 0 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	for path, parts := range map[string][]string{
		"kvm1": {`"name":"web"`, `"projectName":"Project data"`, `"name":"gone"`, `"status":"Running"`, `"freeMemoryBytes":5368709120`},
		"kvm2": {`"name":"web"`, `"status":"Unknown"`},
	} {
		body := a.send("root", "GET", "/api/v1/admin/hosts/"+path, "").Body.String()
		for _, part := range parts {
			if !strings.Contains(body, part) {
				t.Errorf("%s has no %s: %s", path, part, body)
			}
		}
	}
	a.want(a.send("root", "GET", "/api/v1/admin/hosts/kvm3", ""), http.StatusNotFound, "HOST_NOT_FOUND")
	a.want(a.send("member", "GET", "/api/v1/admin/hosts", ""), http.StatusForbidden, "ADMIN_REQUIRED")
	a.want(a.send("member", "GET", "/api/v1/admin/hosts/kvm1", ""), http.StatusForbidden, "ADMIN_REQUIRED")

	fake.vmsError = errors.New("no")
	if body := hostsAPI(t, fake).send("root", "GET", "/api/v1/admin/hosts/kvm1", "").Body.String(); !strings.Contains(body, `"virtualMachinesUnread":true`) {
		t.Errorf("without VMs: %s", body)
	}
	fake.err = errors.New("no")
	b := hostsAPI(t, fake)
	b.want(b.send("root", "GET", "/api/v1/admin/hosts", ""), http.StatusServiceUnavailable, "HOSTS_UNAVAILABLE")
	c := hostsAPI(t, nil)
	c.want(c.send("root", "GET", "/api/v1/admin/hosts", ""), http.StatusNotImplemented, "HOSTS_DISABLED")
}

func TestHideHostNames(t *testing.T) {
	names := []string{"kvm1.example.com", "10.0.0.12", "kvm10", "kvm1"}
	for text, want := range map[string]string{
		"kvm1":                                             "a host",
		"kvm1 and kvm10, kvm1.":                            "a host and a host, a host.",
		"the VM kvm1-test and my-kvm1":                     "the VM kvm1-test and my-kvm1",
		"kvm1-test on kvm1":                                "kvm1-test on a host",
		"kvm11 kvm1kvm1 xkvm1":                             "kvm11 kvm1kvm1 xkvm1",
		"kvm1kvm1 kvm1":                                    "kvm1kvm1 a host",
		"dial https://10.0.0.12:10250/x":                   "dial https://a host:10250/x",
		"10.0.0.120 is another":                            "10.0.0.120 is another",
		"at kvm1.example.com":                              "at a host",
		`node "old-7" not found`:                           `node a host not found`,
		"kvm1.lab.example.com. Next":                       "a host. Next",
		"Node kvm9 is not ready":                           "Node a host is not ready",
		"Node worker-a status is now: Node":                "Node a host status is now: Node",
		"node old.example.com: gone":                       "node a host: gone",
		"1 node(s) had untolerated taint, 2 node affinity": "1 node(s) had untolerated taint, 2 node affinity",
		"node is not ready, nodes are available":           "node is not ready, nodes are available",
		"Successfully assigned a/b to old7":                "Successfully assigned a/b to a host",
		"0/3 nodes are available: 3 no":                    "0/3 nodes are available: 3 no",
		"":                                                 "",
	} {
		if got := hideHostNames(text, names); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

// Everything a project shows says where it runs here. Members must not read it, on any route; admins do.
func TestMembersDoNotLearnOfHosts(t *testing.T) {
	const name, address = "secret-host-1", "10.9.8.7"
	says := "on " + name + " at " + address
	answer := map[string]any{"data": []any{map[string]any{
		"name": "kvm", "nodeName": name, "count": int64(9007199254740993), "statusMessage": says,
		"events":  []domain.RuntimeEvent{{Reason: "Scheduled", Message: "Successfully assigned x/y to " + name}},
		"workers": []any{map[string]any{"reason": says}}, "failureMessage": says, "revertError": says,
	}}}
	router := chi.NewRouter()
	for _, method := range []string{"GET", "POST"} {
		router.MethodFunc(method, "/api/v1/projects/{projectID}/things", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, answer) })
	}
	router.Get("/api/v1/projects/{projectID}/broken", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, "CODE", "it is not "+says)
	})

	known := true
	a := newAccountTest(t, router, AccountOptions{HostNames: func() ([]string, bool) {
		if !known {
			return nil, false
		}
		return []string{address, name}, true
	}})
	for _, method := range []string{"GET", "POST"} {
		w := a.send("member", method, "/api/v1/projects/mine/things", "")
		body := w.Body.String()
		if w.Code != http.StatusOK || strings.Contains(body, name) || strings.Contains(body, address) || !strings.Contains(body, "on a host at a host") ||
			!strings.Contains(body, `"count":9007199254740993`) || !strings.Contains(body, `"name":"kvm"`) || !strings.Contains(body, `"reason":"Scheduled"`) {
			t.Errorf("%s as a member: %d %s", method, w.Code, body)
		}
		if body := a.send("root", method, "/api/v1/projects/mine/things", "").Body.String(); strings.Count(body, name) != 6 {
			t.Errorf("%s as an admin: %s", method, body)
		}
	}
	w := a.send("member", "GET", "/api/v1/projects/mine/broken", "")
	if a.want(w, http.StatusConflict, "CODE"); strings.Contains(w.Body.String(), name) || !strings.Contains(w.Body.String(), "it is not on a host") {
		t.Errorf("an error: %s", w.Body)
	}

	// While the hosts' names are not known, nothing the cluster said is shown. What this API says is.
	known = false
	body := a.send("member", "GET", "/api/v1/projects/mine/things", "").Body.String()
	if strings.Contains(body, name) || strings.Contains(body, address) || strings.Count(body, wordsUnknown) != 5 || !strings.Contains(body, `"reason":"Scheduled"`) {
		t.Errorf("without the names: %s", body)
	}
	if body := a.send("member", "GET", "/api/v1/projects/mine/broken", "").Body.String(); !strings.Contains(body, "it is not") {
		t.Errorf("an error without the names: %s", body)
	}
}
