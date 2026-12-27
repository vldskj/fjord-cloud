package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestKubernetesMaintenance(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	ip := f.k.clusters[0].PrivateIP
	upgrade := `{"version":"v1.37.0"}`
	since := time.Date(2026, 12, 1, 1, 2, 3, 0, time.UTC)
	held := &domain.KubernetesMaintenance{Script: "restore-cluster.sh", Since: since}

	for what, lock := range map[string]func(){
		"held":       func() { f.k.held, f.k.lockErr = held, nil },
		"unreadable": func() { f.k.held, f.k.lockErr = nil, errors.New("no") },
	} {
		lock()
		status, code := 409, "KUBERNETES_MAINTENANCE"
		if what == "unreadable" {
			status, code = 502, "KUBERNETES_STATUS_UNAVAILABLE"
		}
		f.expect("PUT", clusterPath+"/version", upgrade, status, code)
		f.expect("DELETE", clusterPath, "", status, code)
		if f.k.clusters[0].Deleting || f.k.clusters[0].Version != "v1.36.0" {
			t.Fatalf("%s: saved all the same", what)
		}
		f.k.storageAsked, f.loop.storageAsked = 0, map[string]time.Time{}
		f.loop.round(ctx)
		if f.k.storageAsked != 0 {
			t.Errorf("%s: the storage is worked on", what)
		}
		f.wantCalls(what)
		f.answers("GET", clusterPath, "", 200, `"status":"Running"`)
	}

	// Workers go on, also when the lock cannot be read.
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(ctx)
	if f.k.made != 1 {
		t.Errorf("%d workers made", f.k.made)
	}
	f.k.calls = nil

	// What was saved just before the lock waits for its end.
	f.k.held, f.k.lockErr = nil, nil
	f.expect("PUT", clusterPath+"/version", upgrade, 202, "")
	f.k.held = held
	f.loop.round(ctx)
	if slices.ContainsFunc(f.k.calls, func(call string) bool { return strings.HasPrefix(call, "apply") }) {
		t.Errorf("upgraded under the lock: %q", f.k.calls)
	}
	f.k.held, f.k.calls = nil, nil
	f.loop.round(ctx)
	if !slices.Contains(f.k.calls, "apply k8s-prod v1.37.0 "+ip) {
		t.Errorf("not upgraded after it: %q", f.k.calls)
	}
	f.expect("DELETE", clusterPath, "", 202, "")
	f.k.held, f.k.calls = held, nil
	f.loop.round(ctx)
	f.wantCalls("a deletion under the lock")
	f.answers("GET", clusterPath, "", 200, `"maintenance":{"since":"2026-12-01T01:02:03Z"}`)
	if err := f.loop.step(ctx, f.k.clusters[0]); err == nil || !strings.Contains(err.Error(), "locked by restore-cluster.sh since 2026-12-01T01:02:03Z") {
		t.Errorf("a lock that keeps a deletion waiting for hours: %v", err)
	}
	f.k.calls = nil
	f.k.held = nil
	for range 5 {
		f.loop.round(ctx)
	}
	if len(f.k.clusters) != 0 {
		t.Errorf("not deleted after it: %q", f.k.calls)
	}
}

func TestMaintenanceIsToldToAdminsInFull(t *testing.T) {
	m := kubernetesMaintenance{Script: "upgrade-etcd.sh", Since: time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC)}
	w := httptest.NewRecorder()
	(&apiError{409, "KUBERNETES_MAINTENANCE", m}).write(w)
	for _, want := range []string{`"maintenance":{"script":"upgrade-etcd.sh","since":"2026-12-27T01:02:03Z"}`, "--unlock in deploy/dev/kamaji/README.md"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s lacks %s", w.Body, want)
		}
	}
	m.Script = ""
	w = httptest.NewRecorder()
	(&apiError{409, "KUBERNETES_MAINTENANCE", m}).write(w)
	if body := w.Body.String(); strings.Contains(body, "script") || strings.Contains(body, "README") || !strings.Contains(body, "since 2026-12-27T01:02:03Z") {
		t.Errorf("a member is told %s", body)
	}
}

// What goes on for longer than a round is one failure, not one that comes and goes.
func TestFailuresStayUntilTheNextLook(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	failing := func(what string) {
		t.Helper()
		clear(f.loop.storageAsked)
		for i := range 3 {
			if err := f.loop.step(ctx, f.k.clusters[0]); err == nil {
				t.Errorf("%s: round %d says nothing", what, i)
			}
		}
	}
	f.k.held = &domain.KubernetesMaintenance{Script: "upgrade-etcd.sh", Since: time.Now().Add(-3 * time.Hour)}
	failing("an old lock")
	f.k.held, f.k.lockErr = nil, errors.New("no")
	failing("a lock that cannot be read")
	f.k.lockErr = nil
	clear(f.loop.storageAsked)
	if err := f.loop.step(ctx, f.k.clusters[0]); err != nil {
		t.Errorf("after it: %v", err)
	}
	f.k.held = &domain.KubernetesMaintenance{Script: "upgrade-etcd.sh", Since: time.Now()}
	if err := f.loop.step(ctx, f.k.clusters[0]); err != nil {
		t.Errorf("a fresh lock: %v", err)
	}
}
