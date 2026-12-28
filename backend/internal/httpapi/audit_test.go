package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

type fakeAudit struct {
	mu      sync.Mutex
	entries []domain.AuditEntry
	filter  domain.AuditFilter
	listed  []domain.AuditEntry
	names   map[string]string // by project, parameter and ID
	asked   []string
	stuck   bool

	startErr error
}

func (f *fakeAudit) AuditName(ctx context.Context, projectID, param, id string) (string, error) {
	if f.stuck {
		<-ctx.Done()
		return "", ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := projectID + " " + param + " " + id
	f.asked = append(f.asked, key)
	return f.names[key], nil
}

func (f *fakeAudit) StartAudit(_ context.Context, e domain.AuditEntry) (int64, error) {
	if f.startErr != nil {
		return 0, f.startErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return int64(len(f.entries)), nil
}

func (f *fakeAudit) FinishAudit(ctx context.Context, id int64, end domain.AuditEntry) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e := &f.entries[id-1]
	e.TargetID, e.TargetName, e.Status, e.ErrorCode, e.Detail = end.TargetID, end.TargetName, end.Status, end.ErrorCode, end.Detail
	return nil
}

func (f *fakeAudit) CountAudit(ctx context.Context, e domain.AuditEntry) error {
	id, _ := f.StartAudit(ctx, e)
	return f.FinishAudit(ctx, id, e)
}

func (f *fakeAudit) ListAudit(_ context.Context, filter domain.AuditFilter) ([]domain.AuditEntry, error) {
	f.filter = filter
	return f.listed, nil
}

func (f *fakeAudit) take() []domain.AuditEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken := f.entries
	if len(taken) > 0 && taken[len(taken)-1].Status == 0 {
		return slices.Clone(taken) // still running
	}
	f.entries = nil
	return taken
}

func newAuditTest(t *testing.T, inner http.Handler) (accountTest, *fakeAudit) {
	audit := &fakeAudit{}
	return newAccountTest(t, inner, AccountOptions{Audit: audit}), audit
}

func TestEveryChangeIsAudited(t *testing.T) {
	api := NewRouter("test", &fakeCatalogStore{})
	for _, router := range []http.Handler{api, newAccounts(api, newFakeAccounts(t), AccountOptions{Cost: 4}).own} {
		_ = chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			route = strings.TrimSuffix(route, "/")
			// These read, but let somebody in.
			lets := strings.HasSuffix(route, "/console/stream") || strings.HasSuffix(route, "/vnc") || strings.HasSuffix(route, "/kubeconfig")
			if route == "/api/v1/auth/login" || method == "GET" && !lets {
				return nil
			}
			a, audit := newAuditTest(t, api)
			a.send("root", method, pathParam.ReplaceAllString(strings.Replace(route, "{projectID}", "mine", 1), "x"), "{")
			got := audit.take()
			if len(got) != 1 || got[0].Action != method+" "+route || got[0].UserID != "root" || got[0].Status == 0 {
				t.Errorf("%s %s: %+v", method, route, got)
			} else if strings.HasPrefix(route, "/api/v1/projects/{projectID}/") && got[0].ProjectID != "mine" {
				t.Errorf("%s %s: project %q", method, route, got[0].ProjectID)
			}
			return nil
		})
	}
}

func TestAuditEntries(t *testing.T) {
	inner := chi.NewRouter()
	inner.Post("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": "mine-web"}})
	})
	inner.Delete("/api/v1/projects/{projectID}/vms/{vmID}", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, "BUSY", "busy")
	})
	inner.Get("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	inner.Delete("/api/v1/projects/{projectID}/vms/{vmID}/cdroms/{index}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	const subnets = "/api/v1/projects/{projectID}/networks/{networkID}/subnets"
	inner.Post(subnets, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"data": map[string]string{"id": "mine-net-a"}})
	})
	inner.Post("/api/v1/projects/{projectID}/vms/{vmID}/stop", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusAccepted, map[string]any{"data": map[string]string{"id": "v1"}})
	})
	a, audit := newAuditTest(t, inner)
	const vms = "/api/v1/projects/{projectID}/vms"

	for name, c := range map[string]struct {
		user, method, path string
		want               *domain.AuditEntry
	}{
		"created":         {"member", "POST", "/api/v1/projects/mine/vms?password=hunter2", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + vms, TargetID: "mine-web", Status: 201}},
		"failed":          {"member", "DELETE", "/api/v1/projects/mine/vms/v1", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: "v1", Status: 409, ErrorCode: "BUSY"}},
		"of a VM":         {"member", "DELETE", "/api/v1/projects/mine/vms/v1/cdroms/0", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}/cdroms/{index}", TargetID: "v1/0", Status: 204}},
		"created in one":  {"member", "POST", "/api/v1/projects/mine/networks/net/subnets", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + subnets, TargetID: "net/mine-net-a", Status: 201}},
		"answers with it": {"member", "POST", "/api/v1/projects/mine/vms/v1/stop", &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "POST " + vms + "/{vmID}/stop", TargetID: "v1", Status: 202}},
		"refused change":  {"outsider", "DELETE", "/api/v1/projects/mine/vms/v1", &domain.AuditEntry{UserID: "outsider", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: "v1", Status: 404, ErrorCode: "PROJECT_NOT_FOUND"}},
		"refused read":    {"outsider", "GET", "/api/v1/projects/mine/vms", &domain.AuditEntry{UserID: "outsider", ProjectID: "mine", Action: "GET " + vms, Status: 404, ErrorCode: "PROJECT_NOT_FOUND"}},
		"admin only":      {"member", "GET", "/api/v1/admin/users", &domain.AuditEntry{UserID: "member", Action: "GET /api/v1/admin/users", Status: 403, ErrorCode: "ADMIN_REQUIRED"}},
		"read":            {"member", "GET", "/api/v1/projects/mine/vms", nil},
		"nobody":          {"", "DELETE", "/api/v1/projects/mine/vms/v1", nil},
		"no such route":   {"member", "POST", "/api/v1/projects/mine/secret-text", nil},
		"long and broken": {"member", "DELETE", "/api/v1/projects/mine/vms/%00%FF" + strings.Repeat("a", 5000), &domain.AuditEntry{UserID: "member", ProjectID: "mine", Action: "DELETE " + vms + "/{vmID}", TargetID: strings.Repeat("a", 200), Status: 409, ErrorCode: "BUSY"}},
	} {
		a.send(c.user, c.method, c.path, `{"password":"hunter2"}`)
		got := audit.take()
		if c.want == nil && len(got) != 0 || c.want != nil && (len(got) != 1 || got[0] != *c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

func TestAuditNamesTheTarget(t *testing.T) {
	const project = "/api/v1/projects/{projectID}"
	audit := &fakeAudit{}
	inner := chi.NewRouter()
	made := func(status int, data string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"data":` + data + `}`))
		}
	}
	inner.Post(project+"/vms", made(201, `{"id":"v2","name":" new\u0000\n\u202eweb "}`))
	inner.Post(project+"/images", made(202, `{"id":"i2","name":"`+strings.Repeat("가", 150)+`"}`))
	inner.Post(project+"/floating-ips", made(201, `{"id":"f2","address":"10.0.0.9"}`))
	inner.Post(project+"/networks/{networkID}/subnets", made(201, `{"id":"s2","name":"front"}`))
	inner.Post(project+"/vms/{vmID}/stop", made(202, `{"id":"v1","name":"not this"}`))
	inner.Delete(project+"/networks/{networkID}/subnets/{subnetID}", made(204, ``))
	inner.Delete(project+"/vms/{vmID}/cdroms/{index}", made(204, ``))
	inner.Delete(project+"/vms/{vmID}", func(w http.ResponseWriter, _ *http.Request) {
		audit.mu.Lock()
		audit.names = nil // gone with it
		audit.mu.Unlock()
		w.WriteHeader(204)
	})
	inner.Get(project+"/vms/{vmID}/vnc", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("elsewhere") {
			writeError(w, 403, "ORIGIN_NOT_ALLOWED", "no")
		}
	})
	inner.Get(project+"/vms/{vmID}", made(200, `{}`))
	inner.Patch("/api/v1/admin/machine-types/{machineTypeID}", func(w http.ResponseWriter, _ *http.Request) {
		audit.mu.Lock()
		audit.names[" machineTypeID m1"] = "after"
		audit.mu.Unlock()
		w.WriteHeader(200)
	})
	a := newAccountTest(t, inner, AccountOptions{Audit: audit})
	for name, c := range map[string]struct {
		user, method, path string
		want, asked        string
	}{
		"deleted":               {"member", "DELETE", "/projects/mine/vms/v1", "web", "mine vmID v1"},
		"made":                  {"member", "POST", "/projects/mine/vms", "newweb", ""},
		"a long name":           {"member", "POST", "/projects/mine/images", strings.Repeat("가", 99) + "…", ""},
		"an address":            {"member", "POST", "/projects/mine/floating-ips", "10.0.0.9", ""},
		"made in another":       {"member", "POST", "/projects/mine/networks/n1/subnets", "net/front", "mine networkID n1"},
		"in another":            {"member", "DELETE", "/projects/mine/networks/n1/subnets/s1", "net/back", "mine networkID n1,mine subnetID s1"},
		"in one not read":       {"member", "DELETE", "/projects/mine/networks/n9/subnets/s1", "n9/back", "mine networkID n9,mine subnetID s1"},
		"one not read":          {"member", "DELETE", "/projects/mine/networks/n1/subnets/s9", "net/s9", "mine networkID n1,mine subnetID s9"},
		"neither read":          {"member", "DELETE", "/projects/mine/networks/n9/subnets/s9", "", "mine networkID n9,mine subnetID s9"},
		"made in one not read":  {"member", "POST", "/projects/mine/networks/n9/subnets", "n9/front", "mine networkID n9"},
		"part of a VM":          {"member", "DELETE", "/projects/mine/vms/v1/cdroms/0", "web", "mine vmID v1"},
		"changed":               {"member", "POST", "/projects/mine/vms/v1/stop", "web", "mine vmID v1"},
		"let in":                {"member", "GET", "/projects/mine/vms/v1/vnc", "web", "mine vmID v1"},
		"refused later":         {"member", "GET", "/projects/mine/vms/v1/vnc?elsewhere", "", "mine vmID v1"},
		"renamed":               {"root", "PATCH", "/admin/machine-types/m1", "before", " machineTypeID m1"},
		"unknown":               {"member", "DELETE", "/projects/mine/vms/v9", "", "mine vmID v9"},
		"not a member":          {"outsider", "DELETE", "/projects/mine/vms/v1", "", ""},
		"not let in":            {"outsider", "GET", "/projects/mine/vms/v1/vnc", "", ""},
		"not an admin":          {"member", "PATCH", "/admin/machine-types/m1", "", ""},
		"only read":             {"member", "GET", "/projects/mine/vms/v1", "", ""},
		"only read, not theirs": {"outsider", "GET", "/projects/mine/vms/v1", "", ""},
	} {
		audit.asked = nil
		audit.names = map[string]string{"mine vmID v1": "web", "mine networkID n1": "net", "mine subnetID s1": "back", " machineTypeID m1": "before"}
		a.send(c.user, c.method, "/api/v1"+c.path, "")
		got := ""
		for _, e := range audit.take() {
			got += e.TargetName
		}
		if asked := strings.Join(audit.asked, ","); got != c.want || asked != c.asked {
			t.Errorf("%s: %q after asking %q, want %q and %q", name, got, asked, c.want, c.asked)
		}
	}

	// Names are only for an entry there is: without one nobody waits for them.
	audit.asked, audit.startErr = nil, errors.New("full")
	if w := a.send("member", "DELETE", "/api/v1/projects/mine/networks/n1/subnets/s1", ""); w.Code != 204 || len(audit.asked) != 0 {
		t.Errorf("without an entry: %d after asking %q", w.Code, audit.asked)
	}
	audit.startErr = nil

	// A database that does not answer costs a moment, and only the name.
	audit.stuck = true
	began := time.Now()
	w := a.send("member", "DELETE", "/api/v1/projects/mine/networks/n1/subnets/s1", "")
	if got := audit.take(); w.Code != 204 || len(got) != 1 || got[0].TargetName != "" || got[0].TargetID != "n1/s1" || time.Since(began) > patience {
		t.Errorf("stuck: %d after %s, %+v", w.Code, time.Since(began), got)
	}
}

// Whatever a route is about has a name in the log, or none on purpose.
func TestAuditKnowsEveryParameter(t *testing.T) {
	_ = chi.Walk(NewRouter("test", &fakeCatalogStore{}).(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		for _, param := range pathParam.FindAllString(route, -1) {
			param = strings.Trim(param, "{}")
			if _, ok := storepkg.AuditNames[param]; !ok && !slices.Contains([]string{"projectID", "index", "ruleID", "hostName", "storageName"}, param) {
				t.Errorf("%s %s: no name for %s", method, route, param)
			}
		}
		return nil
	})
}

func TestLoginsAreAudited(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for _, c := range []struct {
		id, password, user, code string
		status                   int
	}{
		{"member", testPassword, "member", "", 200},
		{"member", "wrong", "member", "LOGIN_FAILED", 401},
		{"gone", testPassword, "gone", "LOGIN_FAILED", 401},
		{"hunter2", "x", "", "LOGIN_FAILED", 401},
		{"My Password!", "x", "", "LOGIN_FAILED", 401},
	} {
		a.login(c.id, c.password)
		want := domain.AuditEntry{UserID: c.user, Action: "POST /api/v1/auth/login", Status: c.status, ErrorCode: c.code}
		if got := audit.take(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %+v, want %+v", c.id, got, want)
		}
	}
}

func TestAuditHoldsNoTemporaryPassword(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	w := a.send("root", "POST", "/api/v1/admin/users", `{"id":"minji","displayName":"M","role":"user"}`)
	var made struct {
		Data struct{ TemporaryPassword string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || made.Data.TemporaryPassword == "" {
		t.Fatalf("%v: %s", err, w.Body)
	}
	got := audit.take()
	raw, _ := json.Marshal(got)
	if len(got) != 1 || got[0].TargetID != "minji" || strings.Contains(string(raw), made.Data.TemporaryPassword) {
		t.Errorf("%s", raw)
	}
}

func TestAuditSaysWhoWasLetIntoAProject(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for body, want := range map[string]string{
		`{"userIds":["outsider"]}`:           "outsider",
		`{"userIds":["outsider","member"]}`:  "outsider,member",
		`{"userIds":["hunter2-not-a-user"]}`: "",
	} {
		w := a.send("root", "POST", "/api/v1/admin/projects/mine/members", body)
		if got := audit.take(); len(got) != 1 || got[0].ProjectID != "mine" || got[0].TargetID != want || (w.Code == 204) != (want != "") {
			t.Errorf("%s: %d %+v, want %q", body, w.Code, got, want)
		}
	}
}

func TestAuditSaysWhatChangedOfAUser(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for _, c := range []struct{ method, path, body, want string }{
		{"PATCH", "/member", `{"role":"admin"}`, "role:admin"},
		{"PATCH", "/member", `{"displayName":"hunter2","disabled":true}`, "name disabled:true"},
		{"PATCH", "/member", `{"role":"hunter2"}`, ""},
		{"POST", "", `{"id":"minji","displayName":"M","role":"admin"}`, "role:admin"},
	} {
		a.send("root", c.method, "/api/v1/admin/users"+c.path, c.body)
		if got := audit.take(); len(got) != 1 || got[0].Detail != c.want {
			t.Errorf("%s: %+v, want %q", c.body, got, c.want)
		}
	}
}

func TestAuditSaysTheNewLimits(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	for body, want := range map[string]string{
		`{"quota":{"vms":3,"cpuMillis":500}}`: "cpuMillis:500 vms:3",
		`{"quota":{}}`:                        "quota:none",
		`{"quota":{"hunter2":1}}`:             "",
		`{"name":"hunter2"}`:                  "",
	} {
		a.send("root", "PATCH", "/api/v1/admin/projects/mine", body)
		if got := audit.take(); len(got) != 1 || got[0].Detail != want {
			t.Errorf("%s: %+v, want %q", body, got, want)
		}
	}
}

func TestListAudit(t *testing.T) {
	a, audit := newAuditTest(t, reached)
	const logs = "/api/v1/admin/audit-logs"
	a.want(a.send("member", "GET", logs, ""), 403, "ADMIN_REQUIRED")
	for _, bad := range []string{"?before=x", "?before=-1", "?since=yesterday", "?result=good"} {
		a.want(a.send("root", "GET", logs+bad, ""), 400, "INVALID_AUDIT_FILTER")
	}

	audit.listed = make([]domain.AuditEntry, auditPage+1)
	audit.listed[0].TargetID = "web"
	w := a.send("root", "GET", logs+"?before=9&since=2026-12-26T00:00:00Z&projectId=data&result=refused&q=+web+", "")
	want := domain.AuditFilter{Before: 9, Since: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC), ProjectID: "data", Result: "refused", Search: "web", Limit: auditPage + 1}
	if audit.filter != want {
		t.Errorf("filter %+v, want %+v", audit.filter, want)
	}
	var page struct {
		Data struct {
			Entries []domain.AuditEntry
			More    bool
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Data.Entries) != auditPage || page.Data.Entries[0].TargetID != "web" || !page.Data.More {
		t.Errorf("%v: %d %+v", err, w.Code, page.Data)
	}
	audit.listed = nil
	if w := a.send("root", "GET", logs, ""); strings.TrimSpace(w.Body.String()) != `{"data":{"entries":[],"more":false}}` {
		t.Errorf("nothing: %s", w.Body)
	}
}

// The screen names what was done. A route it does not know would show as it is.
func TestScreenKnowsEveryAuditedRoute(t *testing.T) {
	names, err := os.ReadFile("../../../frontend/src/auditActions.ts")
	if err != nil {
		t.Fatal(err)
	}
	api := NewRouter("test", &fakeCatalogStore{})
	for _, router := range []http.Handler{api, newAccounts(api, newFakeAccounts(t), AccountOptions{Cost: 4}).own} {
		_ = chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			action := method + " " + strings.TrimSuffix(route, "/")
			if (method != "GET" || letsIn(action)) && !strings.Contains(string(names), `"`+strings.Replace(action, "/api/v1", "", 1)+`":`) {
				t.Errorf("no name for %s", action)
			}
			return nil
		})
	}
}

// Somebody closes the page while their console is being opened. That is no failure, but a refusal stays one, and a
// change goes on without them.
func TestAuditOfARequestLeftByItsClient(t *testing.T) {
	const vm = "/api/v1/projects/{projectID}/vms/{vmID}"
	for name, c := range map[string]struct {
		method, path string
		status       int
		code         string
		want         int
	}{
		"console":        {"GET", vm + "/console/stream", 500, "VM_CONSOLE_UNAVAILABLE", 499},
		"screen":         {"GET", vm + "/vnc", 404, "VM_NOT_FOUND", 499},
		"refused":        {"GET", vm + "/vnc", 403, "ORIGIN_NOT_ALLOWED", 403},
		"not in project": {"GET", vm + "/vnc", 404, "PROJECT_NOT_FOUND", 404},
		"change":         {"DELETE", vm, 500, "VM_DELETE_FAILED", 500},
	} {
		asked := make(chan struct{})
		inner := chi.NewRouter()
		inner.MethodFunc(c.method, c.path, func(w http.ResponseWriter, r *http.Request) {
			close(asked)
			<-r.Context().Done()
			writeError(w, c.status, c.code, "it could not be read")
		})
		a, audit := newAuditTest(t, inner)
		server := httptest.NewServer(a.api)
		ctx, leave := context.WithCancel(context.Background())
		go func() { <-asked; leave() }()
		r, _ := http.NewRequestWithContext(ctx, c.method, server.URL+pathParam.ReplaceAllString(strings.Replace(c.path, "{projectID}", "mine", 1), "x"), nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
		if _, err := http.DefaultClient.Do(r); err == nil {
			t.Errorf("%s: it got an answer", name)
		}
		server.Close() // waits for the handler
		if got := audit.take(); len(got) != 1 || got[0].Status != c.want || got[0].ErrorCode != c.code {
			t.Errorf("%s: %+v, want %d", name, got, c.want)
		}
	}
}

// The browser is gone before the change ends, and a console is taken over from the server.
func TestAuditEndsAfterTheRequest(t *testing.T) {
	inner := chi.NewRouter()
	inner.Post("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202) })
	inner.Get("/api/v1/projects/{projectID}/vms/{vmID}/console/stream", func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n\r\n"))
		conn.Close()
	})
	a, audit := newAuditTest(t, inner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("POST", "/api/v1/projects/mine/vms", nil).WithContext(ctx)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
	a.api.ServeHTTP(httptest.NewRecorder(), r)
	if got := audit.take(); len(got) != 1 || got[0].Status != 202 {
		t.Errorf("cancelled: %+v", got)
	}

	server := httptest.NewServer(a.api)
	r, _ = http.NewRequest("GET", server.URL+"/api/v1/projects/mine/vms/v1/console/stream", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "token-member"})
	if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != 101 {
		t.Errorf("console: %v %v", resp, err)
	}
	server.Close()
	var got []domain.AuditEntry
	waitFor(t, "the console's end in the log", func() bool { // nobody waits for a handler that took the connection
		got = audit.take()
		return len(got) == 1 && got[0].Status != 0
	})
	if len(got) != 1 || got[0].Status != 101 || got[0].TargetID != "v1" {
		t.Errorf("console: %+v", got)
	}
}
