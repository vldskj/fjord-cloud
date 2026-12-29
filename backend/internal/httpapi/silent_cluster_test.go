package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

// silentRouter is clusterRouter over a Kubernetes API that takes every request and never answers.
func silentRouter(t *testing.T) http.Handler {
	t.Helper()
	return clusterRouter(t, func(http.ResponseWriter, *http.Request) bool { return false })
}

// clusterRouter is the real API with a project that has one or more of everything, over the real clients of a
// Kubernetes API. What answer returns false for is never answered.
func clusterRouter(t *testing.T, answer func(http.ResponseWriter, *http.Request) bool) http.Handler {
	t.Helper()
	end := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if answer(w, r) {
			return
		}
		select {
		case <-r.Context().Done():
		case <-end:
		}
	}))
	t.Cleanup(func() { close(end); server.Close() })
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(fmt.Sprintf(`{"apiVersion": "v1", "kind": "Config", "current-context": "c",
		"clusters": [{"name": "c", "cluster": {"server": %q}}], "contexts": [{"name": "c", "context": {"cluster": "c", "user": ""}}]}`, server.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reader, err := kubevirt.NewDynamicStatusReader("fjord-vms", "kvirt", kubeconfig)
	must(err)
	reader.UseBackups("fjord-system/backup")
	bootLogs, err := kubevirt.NewKubernetesBootLogReader("fjord-vms", kubeconfig)
	must(err)
	containers, err := kubevirt.NewContainerCluster(kubevirt.ContainerConfig{Namespace: "fjord-containers", NetworkNamespace: "fjord-vms", RuntimeClass: "kata"}, kubeconfig)
	must(err)
	controlPlanes, err := kubevirt.NewControlPlanes("fjord-kubernetes", kubeconfig)
	must(err)
	consoles, err := kubevirt.NewConsoleStreamer("fjord-vms", kubeconfig)
	must(err)
	inOne, err := kubevirt.NewDynamicStatusReader("fjord-vms", "one", kubeconfig)
	must(err)
	storages, err := kubevirt.NewStorages(inOne, "fjord-system/db")
	must(err)

	const project = "platform"
	seen := time.Now()
	ips := []domain.IPRange{{}}
	store := &fakeCatalogStore{
		vms:           []domain.VirtualMachine{{ID: "one", ProjectID: project, SubnetID: "one", Status: "Provisioning"}},
		volumes:       []domain.Volume{{ID: "one", ProjectID: project, VMID: "one"}},
		snapshots:     []domain.Snapshot{{ID: "one", ProjectID: project, VolumeID: "one"}, {ID: "old", ProjectID: project, VolumeID: "one", ReadyAt: &seen}},
		groups:        []domain.SecurityGroupDetail{{SecurityGroup: domain.SecurityGroup{ID: "one", ProjectID: project, NetworkID: "one"}}},
		containers:    []domain.Container{{ID: "one", ProjectID: project, NetworkID: "one", SubnetID: "one", Generation: 1, Launched: true}},
		loadBalancers: []domain.LoadBalancer{{ID: "one", ProjectID: project, NetworkID: "one", SubnetID: "one", Status: "Provisioning"}},
		floatingIPs:   []domain.FloatingIP{{ID: "one", ProjectID: project, Status: "Provisioning", Target: &domain.FloatingIPTarget{Type: "vm", ID: "one"}}},
	}
	for i := range 12 {
		id := []string{"one", fmt.Sprint("n", i)}[min(i, 1)]
		store.networks = append(store.networks, domain.Network{ID: id, ProjectID: project, OVNVPCName: id, Status: "Ready"})
		store.subnets = append(store.subnets, domain.Subnet{ID: id, ProjectID: project, NetworkID: "one", OVNSubnetName: id, Status: "Ready", Type: "public"})
	}
	clusters := &fakeKubernetes{}
	for i := range 8 {
		clusters.clusters = append(clusters.clusters, domain.KubernetesCluster{ID: []string{"one", fmt.Sprint("k", i)}[min(i, 1)], ProjectID: project, NetworkID: "one", SubnetID: "one", Version: "v1.37.4"})
	}
	return NewRouterWithDependencies(Dependencies{
		Version: "test", Store: store, StatusReader: reader, NetworkStatusReader: reader, VolumeStateReader: reader, SnapshotStateReader: reader,
		BootLogReader: bootLogs, Containers: containers, ConsoleStreamer: consoles, OVNExternalNetwork: "external", FloatingIPNetwork: "external", FloatingIPRanges: ips,
		VMUsage:   &fakeUsage{},
		Hosts:     reader,
		HostUsage: &fakeHostUsage{},
		Storage:   &fakeStorage{}, Storages: storages,
		VMMoves:    &VMMoves{Store: &fakeMoves{}},
		Kubernetes: &Kubernetes{Store: clusters, ControlPlanes: controlPlanes, Tenants: clusters, Workers: fakeWorkers{clusters}, Links: clusters, Versions: []string{"v1.37.4"}},
	})
}

// Whatever is only looked at is answered within 5 seconds, however long the cluster takes. A new route is among them by
// itself; when it answers 404 here, give the project one of what it shows.
func TestLooksAreAnsweredWithoutTheCluster(t *testing.T) {
	router := silentRouter(t)
	var paths []string
	err := chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet {
			path := pathParam.ReplaceAllString(strings.Replace(route, "{projectID}", "platform", 1), "one")
			paths = append(paths, strings.TrimSuffix(path, "/"))
		}
		return nil
	})
	if err != nil || len(paths) < 25 {
		t.Fatalf("walked %d routes: %v", len(paths), err)
	}
	paths = append(paths, "/api/v1/projects/platform/containers/one/logs?follow=1", "/api/v1/projects/platform/vms/one/usage?range=24h", "/api/v1/admin/hosts/one/usage?range=24h", "/api/v1/admin/storages/one/usage?range=7d")

	type answer struct {
		code int
		body string
		took time.Duration
	}
	answers := make([]answer, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Go(func() {
			// One that does not end by itself is ended, and then counts as late.
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			w, start := httptest.NewRecorder(), time.Now()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
			answers[i] = answer{w.Code, w.Body.String(), time.Since(start)}
		})
	}
	wg.Wait()
	data := map[string]string{}
	for i, path := range paths {
		a := answers[i]
		t.Logf("%-75s %d %.1f s", path, a.code, a.took.Seconds())
		if a.took > 5*time.Second {
			t.Errorf("%s took %v", path, a.took)
		}
		if a.code == http.StatusNotFound || a.code == http.StatusNotImplemented || strings.Contains(a.body, "NOT_RUNNING") {
			t.Errorf("%s does not get as far as the cluster: %d %s", path, a.code, a.body)
		}
		data[strings.TrimPrefix(path, "/api/v1/projects/platform")] = a.body
	}

	// What the database has is shown, and what only the cluster knows is said to be unknown.
	for path, want := range map[string][]string{
		"/vms":                     {`"status":"Unknown"`},
		"/vms/one":                 {`"runtimeStatus":"Unknown"`, `"stateUnread":true`, `"subnet":{"id":"one"`},
		"/volumes":                 {`"stateUnread":true`},
		"/volumes/one":             {`"stateUnread":true`},
		"/snapshots":               {`"id":"one"`, `"status":"Unknown"`, `"status":"Ready"`, `"stateUnread":true`},
		"/snapshots/one":           {`"status":"Unknown"`, `"stateUnread":true`},
		"/networks":                {`"status":"Unknown"`},
		"/networks/one/subnets":    {`"status":"Unknown"`},
		"/security-groups/one":     {`"addressesUnread":true`},
		"/containers":              {`"id":"one"`, `"status":"Unknown"`, `"stateUnread":true`},
		"/containers/one":          {`"id":"one"`, `"status":"Unknown"`, `"stateUnread":true`},
		"/kubernetes-clusters":     {`"id":"one"`, `"status":"Unknown"`, `"stateUnread":true`},
		"/kubernetes-clusters/one": {`"id":"one"`, `"status":"Unknown"`, `"stateUnread":true`, `"workerCountChange":"none"`},
		"/load-balancers":          {`"status":"Unknown"`, `"addressesUnread":true`},
		"/load-balancers/one":      {`"status":"Unknown"`, `"addressesUnread":true`},
		"/floating-ips":            {`"status":"Unknown"`},
		"/api/v1/health":           {`"snapshots":true`, `"containers":true`, `"kubernetes":true`, `"unread":["containers","floatingIps","kubernetes","publicSubnets","snapshots"]`},
		"/api/v1/preflight":        {`"status":"Unknown"`},
	} {
		for _, part := range want {
			if !strings.Contains(data[path], part) {
				t.Errorf("%s has no %s: %s", path, part, data[path])
			}
		}
	}
	for path, wrong := range map[string]string{"/networks": `"Ready"`, "/networks/one/subnets": `"Ready"`, "/api/v1/preflight": `"Failed"`} {
		if strings.Contains(data[path], wrong) {
			t.Errorf("%s says %s: %s", path, wrong, data[path])
		}
	}
}

// slowAnswer answers like a cluster in which all is well, half a second after it is asked.
func slowAnswer(w http.ResponseWriter, r *http.Request) bool {
	select {
	case <-time.After(500 * time.Millisecond):
	case <-r.Context().Done():
	}
	w.Header().Set("Content-Type", "application/json")
	for part, status := range map[string]string{
		"/virtualmachines/":         `{"printableStatus": "Running"}`,
		"/virtualmachineinstances/": `{"phase": "Running"}`,
		"/datavolumes/":             `{"phase": "Succeeded"}`,
		"/persistentvolumeclaims/":  `{"phase": "Bound"}`,
		"/subnets/":                 `{"conditions": [{"type": "Ready", "status": "True"}]}`,
		"/tenantcontrolplanes/":     `{}`,
	} {
		if strings.Contains(r.URL.Path, part) {
			fmt.Fprintf(w, `{"apiVersion": "v1", "kind": "Any", "metadata": {"name": "one", "uid": "u"}, "status": %s}`, status)
			return true
		}
	}
	fmt.Fprint(w, `{"apiVersion": "v1", "kind": "AnyList", "metadata": {}, "items": []}`)
	return true
}

// A cluster that takes half a second for each request is slow, not silent: all of it is known within the limit.
func TestASlowClusterIsNotUnknown(t *testing.T) {
	router := clusterRouter(t, slowAnswer)
	silentEvents := clusterRouter(t, func(w http.ResponseWriter, r *http.Request) bool {
		return !strings.HasSuffix(r.URL.Path, "/events") && !strings.Contains(r.URL.Path, "/persistentvolumeclaims/") && slowAnswer(w, r)
	})
	var wg sync.WaitGroup
	for _, c := range []struct {
		router          http.Handler
		path, want, not string
	}{
		{router, "/vms/one", `"runtimeStatus":"Running"`, `"stateUnread"`},
		{router, "/vms/one/console", `"available":true`, `"error"`},
		{router, "/networks/one/subnets", `"status":"Ready"`, `"Unknown"`},
		{router, "/kubernetes-clusters", `"id":"k7"`, `"Unknown"`},
		// The state is known without them, and that they are not there is not said.
		{silentEvents, "/vms/one", `"runtimeStatus":"Running"`, `"events":[]`},
		{silentEvents, "/vms/one", `"stateUnread":true`, `"Unknown"`},
		{silentEvents, "/vms/one/console", `"available":true`, `"error"`},
	} {
		wg.Go(func() {
			w, start := httptest.NewRecorder(), time.Now()
			c.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/projects/platform"+c.path, nil))
			body := w.Body.String()
			if took := time.Since(start); !strings.Contains(body, c.want) || strings.Contains(body, c.not) || took > 3500*time.Millisecond {
				t.Errorf("%s in %v: want %s and not %s: %s", c.path, took, c.want, c.not, body)
			}
		})
	}
	wg.Wait()
}

func TestHealthKeepsWhatWasKnown(t *testing.T) {
	e := newSnapEnv()
	health := func() (any, any) {
		_, body := e.get(t, "/api/v1/health")
		return body["snapshots"], body["unread"]
	}
	for _, unserved := range []bool{true, false} {
		e.snaps.unserved, e.snaps.unservedErr = unserved, nil
		health()
		e.snaps.unservedErr = errors.New("no connection")
		if has, unread := health(); has != !unserved || len(unread.([]any)) != 0 {
			t.Errorf("snapshots were %v: %v, unread %v", !unserved, has, unread)
		}
	}
}

// slowLogs answer with their first line once it is written.
type slowLogs struct {
	*fakeContainerCluster
	line chan string
}

func (s slowLogs) Logs(ctx context.Context, _ string, _ bool) (io.ReadCloser, error) {
	select {
	case line := <-s.line:
		return io.NopCloser(strings.NewReader(line)), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A container that has written nothing yet is no cluster that does not answer: its logs begin empty, and go on.
func TestLogsOfAQuietContainer(t *testing.T) {
	defer func(d time.Duration) { statusReadTimeout = d }(statusReadTimeout)
	statusReadTimeout = 100 * time.Millisecond
	f := newContainerFixture(t).withAPI()
	line := make(chan string)
	f.deps.Containers = slowLogs{f.cluster, line}
	server := httptest.NewServer(NewRouterWithDependencies(f.deps))
	defer server.Close()
	logs := server.URL + "/api/v1/projects/platform" + apiPath + "/logs"

	response, err := http.Get(logs + "?follow=1")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("a quiet container: %d", response.StatusCode)
	}
	line <- "hello"
	if text, err := io.ReadAll(response.Body); err != nil || string(text) != "hello" {
		t.Errorf("its first line: %q %v", text, err)
	}

	f.cluster.failNext("read", -1)
	for _, query := range []string{"", "?follow=1"} {
		response, err := http.Get(logs + query)
		if err != nil {
			t.Fatal(err)
		}
		var body struct{ Error struct{ Code string } }
		if err := json.NewDecoder(response.Body).Decode(&body); err != nil || response.StatusCode != 502 || body.Error.Code != "CONTAINER_LOGS_UNAVAILABLE" {
			t.Errorf("logs%s without an answer: %d %v %v", query, response.StatusCode, body, err)
		}
		response.Body.Close()
	}
}
