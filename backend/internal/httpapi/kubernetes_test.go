package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// fakeKubernetes is the store, the control planes and the links of a test. The loop does not run by itself.
type fakeKubernetes struct {
	fakeAccess
	whileAsked   func()   // runs once, while the nodes are read
	noRoom       []string // workers that wait for room
	imageErr     error
	storage      string
	held         *domain.KubernetesMaintenance
	lockErr      error
	storageAsked int
	// certificatesEnd is in ten years when it is zero.
	certificatesEnd time.Time
	certificatesErr error
	onState         func()        // when a control plane is next asked for
	saveFor         time.Duration // how long saving a change may take, when it was last asked
	clusters        []domain.KubernetesCluster
	states          map[string]*domain.KubernetesControlPlaneState
	missing         bool
	askErr          error
	stateErr        error // what reading a control plane fails with
	calls           []string
	fail            string // calls that begin so fail
	// beforeUpgrade stands for what another request does just before an upgrade is saved.
	beforeUpgrade                   func(k *domain.KubernetesCluster)
	unlinkFor                       time.Duration // how long deleting a link may take, when it was last asked
	unlinkErr                       error
	applyErr                        error
	applyFor                        time.Duration // how long writing a control plane may take, when it was last asked
	nodes                           map[string]bool
	vms                             map[string]string // worker to the version it was made with
	podsLeft                        int
	made                            int // workers so far
	noImage                         bool
	tenantErr                       error // of what changes the user's cluster
	nodesErr, networkErr, createErr error
	unfinished                      map[string]bool
	diskStays                       bool
	onDrain                         func() error
	keepPlane                       bool // a deleted control plane stays, terminating
}

func (f *fakeKubernetes) noteSave(ctx context.Context) {
	if end, ok := ctx.Deadline(); ok {
		f.saveFor = time.Until(end)
	}
}

func (f *fakeKubernetes) call(call string) error {
	if f.fail != "" && strings.HasPrefix(call, f.fail) {
		return errors.New("no")
	}
	f.calls = append(f.calls, call)
	return nil
}

func (f *fakeKubernetes) index(projectID, id string) int {
	return slices.IndexFunc(f.clusters, func(k domain.KubernetesCluster) bool { return k.ProjectID == projectID && k.ID == id })
}

func (f *fakeKubernetes) change(projectID, id string, change func(k *domain.KubernetesCluster) error) (domain.KubernetesCluster, error) {
	i := f.index(projectID, id)
	if i < 0 {
		return domain.KubernetesCluster{}, storepkg.ErrNotFound
	}
	err := change(&f.clusters[i])
	return f.clusters[i], err
}

func (f *fakeKubernetes) ListKubernetesClusters(_ context.Context, projectID string) ([]domain.KubernetesCluster, error) {
	return slices.DeleteFunc(slices.Clone(f.clusters), func(k domain.KubernetesCluster) bool { return k.ProjectID != projectID }), nil
}
func (f *fakeKubernetes) ListAllKubernetesClusters(context.Context) ([]domain.KubernetesCluster, error) {
	return slices.Clone(f.clusters), nil
}
func (f *fakeKubernetes) GetKubernetesCluster(_ context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(*domain.KubernetesCluster) error { return nil })
}
func (f *fakeKubernetes) CreateKubernetesCluster(_ context.Context, projectID, privateIP string, limit int, in domain.KubernetesClusterInput) (domain.KubernetesCluster, error) {
	if len(f.clusters) >= limit {
		return domain.KubernetesCluster{}, storepkg.ErrKubernetesLimit
	}
	k := domain.KubernetesCluster{ID: "k8s-" + in.Name, ProjectID: projectID, NetworkID: "platform-app", SubnetID: in.SubnetID, Name: in.Name,
		Version: in.Version, PrivateIP: privateIP, WorkerCount: in.WorkerCount}
	f.clusters = append(f.clusters, k)
	return k, nil
}
func (f *fakeKubernetes) UpgradeKubernetesCluster(ctx context.Context, projectID, id, from string, _ int, version string, versions []string) (domain.KubernetesCluster, error) {
	f.noteSave(ctx)
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error {
		if f.beforeUpgrade != nil {
			f.beforeUpgrade(k)
		}
		if k.Version != from {
			return storepkg.ErrKubernetesChanged
		}
		if err := domain.CheckKubernetesUpgrade(k.Version, version, versions); err != nil {
			return err
		}
		k.Version = version
		return nil
	})
}
func (f *fakeKubernetes) SetKubernetesWorkerCount(ctx context.Context, projectID, id, from string, _, count int) (domain.KubernetesCluster, error) {
	f.noteSave(ctx)
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error {
		if f.beforeUpgrade != nil {
			f.beforeUpgrade(k)
		}
		if k.Version != from {
			return storepkg.ErrKubernetesChanged
		}
		k.WorkerCount = count
		return nil
	})
}
func (f *fakeKubernetes) MarkKubernetesClusterDeleting(_ context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error { k.Deleting = true; return nil })
}
func (f *fakeKubernetes) DeleteKubernetesCluster(_ context.Context, id string) error {
	f.clusters = slices.DeleteFunc(f.clusters, func(k domain.KubernetesCluster) bool { return k.ID == id })
	return f.call("forget " + id)
}

func (f *fakeKubernetes) Available(context.Context) (bool, error) { return !f.missing, f.askErr }
func (f *fakeKubernetes) Apply(ctx context.Context, cp domain.KubernetesControlPlane) error {
	if end, ok := ctx.Deadline(); ok {
		f.applyFor = time.Until(end)
	}
	if f.applyErr != nil {
		return f.applyErr
	}
	if err := f.call("apply " + cp.ID + " " + cp.Version + " " + cp.PrivateIP); err != nil {
		return err
	}
	if f.states[cp.ID] == nil {
		f.states[cp.ID] = &domain.KubernetesControlPlaneState{Message: "starting"}
	}
	return nil
}
func (f *fakeKubernetes) State(_ context.Context, id string) (*domain.KubernetesControlPlaneState, error) {
	if f.onState != nil {
		f.onState()
	}
	if f.stateErr != nil {
		return nil, f.stateErr
	}
	return f.states[id], nil
}
func (f *fakeKubernetes) Delete(_ context.Context, id string) (bool, error) {
	if !f.keepPlane {
		delete(f.states, id)
	}
	return !f.keepPlane, f.call("delete " + id)
}
func (f *fakeKubernetes) KeepStorage(context.Context, string) (string, error) {
	f.storageAsked++
	return f.storage, nil
}
func (f *fakeKubernetes) CertificatesDue(context.Context, string) (time.Time, error) {
	if f.certificatesErr == nil && f.certificatesEnd.IsZero() {
		return time.Now().AddDate(10, 0, 0), nil
	}
	return f.certificatesEnd, f.certificatesErr
}
func (f *fakeKubernetes) Maintenance(context.Context, string) (*domain.KubernetesMaintenance, error) {
	if f.held == nil {
		return nil, f.lockErr
	}
	held := *f.held
	return &held, f.lockErr
}

func (f *fakeKubernetes) ReserveSubnetIP(_ context.Context, _ string, _ domain.Subnet, ip string) error {
	return f.call("reserve " + ip)
}
func (f *fakeKubernetes) ApplyKubernetesLink(_ context.Context, l kubevirt.KubernetesLink) error {
	return f.call("link " + l.PrivateIP + " " + l.Endpoint)
}
func (f *fakeKubernetes) DeleteKubernetesLink(ctx context.Context, l kubevirt.KubernetesLink) error {
	if end, ok := ctx.Deadline(); ok {
		f.unlinkFor = time.Until(end)
	}
	if f.unlinkErr != nil {
		f.calls = append(f.calls, "unlink fails")
		return f.unlinkErr
	}
	return f.call("unlink " + l.PrivateIP)
}

type kubernetesFixture struct {
	lbFixture
	k    *fakeKubernetes
	loop *KubernetesSync
}

const (
	clusterBody = `{"name":"prod","version":"v1.36.0","subnetId":"platform-app-a","machineTypeId":"small","workerCount":0}`
	clusterPath = "/kubernetes-clusters/k8s-prod"
)

func newKubernetesFixture(t *testing.T) kubernetesFixture {
	k := &fakeKubernetes{states: map[string]*domain.KubernetesControlPlaneState{}, nodes: map[string]bool{}, vms: map[string]string{}, unfinished: map[string]bool{}}
	f := newLBFixture(t, func(d *Dependencies) {
		d.Kubernetes = &Kubernetes{Store: k, ControlPlanes: k, Tenants: k, Workers: fakeWorkers{k}, Links: k, Versions: []string{"v1.37.0", "v1.36.0"}, MaxClusters: 2}
	})
	var loop *KubernetesSync
	f.router, _, _, _, loop, _, _, _, _ = NewRouterWithSyncs(f.deps)
	return kubernetesFixture{f, k, loop}
}

// answers expects a success with this in its data.
func (f kubernetesFixture) answers(method, path, body string, status int, want string) {
	f.t.Helper()
	data, err := json.Marshal(f.expect(method, path, body, status, ""))
	if err != nil || !strings.Contains(string(data), want) {
		f.t.Errorf("%s %s: got %s, want %s", method, path, data, want)
	}
}

func (f kubernetesFixture) wantCalls(what string, want ...string) {
	f.t.Helper()
	if !slices.Equal(f.k.calls, want) {
		f.t.Errorf("%s: calls %q, want %q", what, f.k.calls, want)
	}
	f.k.calls = nil
}

// up makes a running cluster and forgets the calls for it.
func (f kubernetesFixture) up() kubernetesFixture {
	f.t.Helper()
	f.expect("POST", "/kubernetes-clusters", clusterBody, 201, "")
	f.loop.round(context.Background())
	*f.k.states["k8s-prod"] = domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0", Endpoint: "10.96.3.4"}
	f.loop.round(context.Background())
	f.k.calls = nil
	return f
}

func TestNothingNewInAHalfDeletedSubnet(t *testing.T) {
	bodies := map[string]string{
		"/load-balancers":      webBody,
		"/containers":          apiBody,
		"/kubernetes-clusters": clusterBody,
		"/vms":                 `{"name":"new","imageId":"i","machineTypeId":"m","subnetId":"platform-app-a"}`,
	}
	for _, status := range []string{domain.SubnetDeleting, domain.SubnetMissing} {
		for path, body := range bodies {
			var f lbFixture
			switch path {
			case "/containers":
				f = newContainerFixture(t).lbFixture
			case "/kubernetes-clusters":
				f = newKubernetesFixture(t).lbFixture
			default:
				f = newLBFixture(t, nil)
			}
			f.reader.subnetStatus = status
			f.expect("POST", path, body, 409, "SUBNET_NOT_USABLE")
		}
	}
}

func TestKubernetesClusterLife(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t)
	f.answers("POST", "/kubernetes-clusters", clusterBody, 201, `"status":"Creating"`)
	ip := f.k.clusters[0].PrivateIP
	f.wantCalls("create", "reserve "+ip)
	f.loop.round(ctx)
	f.wantCalls("without an endpoint", "apply k8s-prod v1.36.0 "+ip)
	state := f.k.states["k8s-prod"]
	*state = domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0", Endpoint: "10.96.3.4"}
	f.loop.round(ctx)
	f.wantCalls("with an endpoint", "apply k8s-prod v1.36.0 "+ip, "link "+ip+" 10.96.3.4")
	f.loop.round(ctx)
	f.wantCalls("settled", "apply k8s-prod v1.36.0 "+ip)
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)

	f.answers("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, `"status":"Upgrading"`)
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, "KUBERNETES_NOT_RUNNING")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":5}`, 409, "KUBERNETES_UPGRADING")
	f.loop.round(ctx)
	f.wantCalls("upgrade", "apply k8s-prod v1.37.0 "+ip)
	state.Ready = false // the control plane is changing over: the upgrade still goes on
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":5}`, 409, "KUBERNETES_UPGRADING")

	f.k.keepPlane = true
	f.answers("DELETE", clusterPath, "", 202, `"status":"Deleting"`)
	if code, _ := f.kubeconfig("minji", "{}"); code != 409 {
		t.Errorf("a kubeconfig of a cluster that goes: %d", code)
	}
	f.loop.round(ctx)
	f.wantCalls("delete", "unlink "+ip, "delete k8s-prod")
	f.k.keepPlane = false
	f.loop.round(ctx)
	f.wantCalls("gone", "unlink "+ip, "delete k8s-prod", "forget k8s-prod")
	f.expect("GET", clusterPath, "", 404, "KUBERNETES_CLUSTER_NOT_FOUND")
}

func TestKubernetesClusterFailures(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t)
	f.k.fail = "reserve"
	f.expect("POST", "/kubernetes-clusters", clusterBody, 502, "KUBERNETES_PROVISION_FAILED")
	if !f.k.clusters[0].Deleting {
		t.Error("a cluster without its address stays")
	}
	f.k.fail = ""
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not cleaned up")
	}

	f.up()
	f.k.fail = "unlink"
	f.expect("DELETE", clusterPath, "", 202, "")
	f.loop.round(ctx)
	if f.k.unlinkFor <= 0 || f.k.unlinkFor > syncDeleteTimeout {
		t.Errorf("a pod that stays holds the VPC for %s", f.k.unlinkFor)
	}
	f.wantCalls("the link stays, so all else must", []string{}...)
	f.k.fail = ""
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not tried again")
	}
}

func TestKubernetesClusterRequests(t *testing.T) {
	f := newKubernetesFixture(t).up()
	for _, c := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"POST", "/kubernetes-clusters", `{`, 400, "INVALID_JSON"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "v1.36.0", "v1.20.0", 1), 400, "INVALID_KUBERNETES_REQUEST"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "platform-app-a", "none", 1), 404, "SUBNET_NOT_FOUND"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "workerCount", "workers", 1), 400, "INVALID_KUBERNETES_REQUEST"},
		{"PUT", clusterPath + "/version", `{"version":"v1.36.0"}`, 400, "INVALID_KUBERNETES_REQUEST"},
		{"PUT", clusterPath + "/worker-count", `{}`, 400, "INVALID_KUBERNETES_REQUEST"},
		{"DELETE", "/kubernetes-clusters/none", "", 404, "KUBERNETES_CLUSTER_NOT_FOUND"},
	} {
		f.expect(c.method, c.path, c.body, c.status, c.want)
	}
	f.answers("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 202, `"workerCount":0`)
	f.answers("GET", "/kubernetes-clusters", "", 200, `"runningVersion":"v1.36.0"`)
}

func TestKubernetesUpgradesAtOnce(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.beforeUpgrade = func(k *domain.KubernetesCluster) { k.Version = "v1.37.0" }
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, "KUBERNETES_NOT_RUNNING")

	f = newKubernetesFixture(t).up()
	f.k.beforeUpgrade = func(k *domain.KubernetesCluster) { k.Version = "v1.37.0" }
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":5}`, 409, "KUBERNETES_NOT_RUNNING")
}

func TestKubernetesControlPlaneRefused(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.k.applyErr = errors.New("cannot read")
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)

	f = newKubernetesFixture(t).up()
	f.k.applyErr = fmt.Errorf("%w: webhook", kubevirt.ErrControlPlaneRefused)
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)
	f.answers("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, `"status":"Upgrading"`)
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Error"`)
	f.k.applyErr = nil
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)
}

func TestKubernetesStuckDelete(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.expect("DELETE", clusterPath, "", 202, "")
	f.k.unlinkErr = fmt.Errorf("wait: %w", context.DeadlineExceeded)
	f.loop.round(ctx)
	f.loop.round(ctx)
	f.wantCalls("the second round leaves the vpc alone", "unlink fails")
	f.k.unlinkErr = nil
	if len(f.loop.failures.logged) != 1 {
		t.Errorf("a cluster left alone no longer fails: %v", f.loop.failures.logged)
	}
	f.loop.stuck = map[string]stuckDelete{}
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not tried again after the pause")
	}
}

func TestKubernetesWaitForTheVPC(t *testing.T) {
	f := newKubernetesFixture(t).up()
	unlock, err := f.loop.locks.lock(context.Background(), vpcLock("platform-app"))
	if err != nil {
		t.Fatal(err)
	}
	const held = 300 * time.Millisecond
	time.AfterFunc(held, unlock)
	f.loop.round(context.Background())
	if f.k.applyFor < changeTimeout-held/2 {
		t.Errorf("waiting for the vpc took from the time for the work: %s left", f.k.applyFor)
	}
}

func TestKubernetesAddressesUnreadable(t *testing.T) {
	f := newKubernetesFixture(t)
	f.reader.usedErr = errors.New("away")
	f.expect("POST", "/kubernetes-clusters", clusterBody, 502, "KUBERNETES_PROVISION_FAILED")
}

func TestKubernetesStuckUpgradeTakesFewerWorkers(t *testing.T) {
	f := newKubernetesFixture(t).up()
	k := &f.k.clusters[0]
	k.WorkerCount, k.Version, k.UpgradedAt = 2, "v1.37.0", time.Now().Add(-2*time.Hour)
	k.Workers = []domain.KubernetesWorker{
		{ID: "w1", Version: "v1.36.0", Joined: true, Ready: true, Status: domain.KubernetesWorkerReady},
		{ID: "w2", Version: "v1.36.0", Joined: true, Ready: true, Status: domain.KubernetesWorkerReady},
		{ID: "w3", Version: "v1.37.0", Status: domain.KubernetesWorkerCreating, CreatedAt: time.Now()},
	}
	f.k.noRoom = []string{"w3"}
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 409, "KUBERNETES_UPGRADING") // the control plane first
	f.k.states["k8s-prod"].Version = "v1.37.0"
	f.answers("GET", clusterPath, "", 200, `"reason":"NO_CAPACITY"`)
	f.answers("GET", "/kubernetes-clusters", "", 200, `"reason":"NO_CAPACITY"`)
	f.answers("GET", clusterPath, "", 200, `"workerCountChange":"fewer"`)
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":3}`, 409, "KUBERNETES_UPGRADING")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")

	// One that is ready was made lately, so it goes on.
	k.Workers[2].Joined, k.Workers[2].Ready = true, true
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 409, "KUBERNETES_UPGRADING")
}

func TestKubernetesSubnetHasRoom(t *testing.T) {
	f := newKubernetesFixture(t)
	// All but some of the subnet's addresses are taken, some of them by these.
	free := func(n int, holders ...string) {
		t.Helper()
		subnet, err := f.deps.Store.GetSubnet(context.Background(), "platform", "platform-app-a")
		if err != nil {
			t.Fatal(err)
		}
		f.reader.used = map[string]string{}
		all := map[string]bool{}
		for {
			ip, err := kubevirt.PickSubnetIP(subnet, all)
			if err != nil {
				break
			}
			all[ip] = true
			if len(all) <= n {
				continue
			}
			f.reader.used[ip] = "another"
			if len(holders) > 0 {
				f.reader.used[ip], holders = holders[0], holders[1:]
			}
		}
	}
	const small = "KUBERNETES_SUBNET_TOO_SMALL"
	body := strings.Replace(clusterBody, `"workerCount":0`, `"workerCount":3`, 1)
	next := strings.Replace(body, "prod", "next", 1)
	free(3)
	f.expect("POST", "/kubernetes-clusters", body, 409, small)
	if len(f.k.clusters) != 0 {
		t.Error("it is there all the same")
	}
	free(4) // three workers and the API
	f.expect("POST", "/kubernetes-clusters", body, 201, "")
	free(6) // its workers are still to come
	f.expect("POST", "/kubernetes-clusters", next, 409, small)
	f.k.states["k8s-prod"] = &domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0"}
	for _, id := range []string{"w1", "w2", "w3"} {
		f.k.clusters[0].Workers = append(f.k.clusters[0].Workers, domain.KubernetesWorker{ID: id, Version: "v1.36.0"})
	}
	free(5, "w1") // two of them have only a record yet
	f.expect("POST", "/kubernetes-clusters", next, 409, small)
	free(2, "w1", "w2")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":5}`, 409, small)
	free(0, "w1", "w2", "w3")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":4}`, 409, small)
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, small)
	f.expect("POST", clusterPath+"/workers/w1/replace", "", 409, small)
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":3}`, 202, "")
	free(1, "w1", "virt-launcher-w2-abcde", "w3")
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	free(4, "w1", "w2", "w3") // the upgrade takes one of them
	f.expect("POST", "/kubernetes-clusters", next, 409, small)
	free(5, "w1", "w2", "w3")
	f.expect("POST", "/kubernetes-clusters", next, 201, "")
}

// A worker that gets its address while a request waits for the VPC takes no second one.
func TestKubernetesRoomIsCountedAfterTheWait(t *testing.T) {
	for path, body := range map[string]string{"/worker-count": `{"workerCount":2}`, "/version": `{"version":"v1.37.0"}`} {
		f := newKubernetesFixture(t).up()
		f.k.clusters[0].WorkerCount = 1
		subnet, err := f.deps.Store.GetSubnet(context.Background(), "platform", "platform-app-a")
		if err != nil {
			t.Fatal(err)
		}
		f.k.onState = func() { // after the first read; one address is left
			f.k.onState = nil
			f.k.clusters[0].Workers = []domain.KubernetesWorker{{ID: "w1", Version: "v1.36.0"}}
			f.reader.used = map[string]string{}
			all := map[string]bool{}
			for ip, err := kubevirt.PickSubnetIP(subnet, all); err == nil; ip, err = kubevirt.PickSubnetIP(subnet, all) {
				if all[ip] = true; len(all) > 1 {
					f.reader.used[ip] = "w1"
				}
			}
		}
		f.expect("PUT", clusterPath+path, body, 202, "")
	}
}

// A database that hangs must not keep the VPC locked for ever, and what a request reads for its answer not at all.
func TestKubernetesSavesInTime(t *testing.T) {
	for path, body := range map[string]string{"/worker-count": `{"workerCount":2}`, "/version": `{"version":"v1.37.0"}`} {
		f := newKubernetesFixture(t).up()
		locked := func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			unlock, err := f.loop.locks.lock(ctx, vpcLock("platform-app"))
			if err == nil {
				unlock()
			}
			return err != nil
		}
		f.k.saveFor = 0
		f.k.beforeUpgrade = func(*domain.KubernetesCluster) {
			if !locked() {
				t.Errorf("%s saves without the lock", path)
			}
			f.k.onState = func() { // for the answer
				if locked() {
					t.Errorf("%s answers under the lock", path)
				}
			}
		}
		f.expect("PUT", clusterPath+path, body, 202, "")
		if f.k.saveFor <= 0 || f.k.saveFor > changeTimeout {
			t.Errorf("%s may save for %s", path, f.k.saveFor)
		}
	}
}

// Two clusters that grow at once must not be promised the same addresses.
func TestKubernetesRoomIsCheckedUnderTheLock(t *testing.T) {
	for path, body := range map[string]string{"/worker-count": `{"workerCount":2}`, "/version": `{"version":"v1.37.0"}`} {
		f := newKubernetesFixture(t).up()
		unlock, err := f.loop.locks.lock(context.Background(), vpcLock("platform-app"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.expect("PUT", clusterPath+path, body, 202, "")
		}()
		select {
		case <-done:
			t.Errorf("%s did not wait for the vpc", path)
		case <-time.After(100 * time.Millisecond):
		}
		unlock()
		<-done
	}
}

// A full cluster takes in no node and no word from one. Its workers must not be replaced for that.
func TestKubernetesFullClusterKeepsItsWorkers(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	k := &f.k.clusters[0]
	k.WorkerCount = 1
	k.Workers = []domain.KubernetesWorker{{ID: "w1", Version: k.Version, CreatedAt: time.Now().Add(-time.Hour)}} // long past its time to join
	f.k.storage = domain.KubernetesStorageFull
	clear(f.loop.storageAsked)
	f.loop.round(ctx)
	if w := f.k.clusters[0].Workers; len(w) != 1 || !w[0].DeletingAt.IsZero() {
		t.Errorf("workers of a full cluster: %+v", w)
	}
	f.answers("GET", clusterPath, "", 200, `"storage":"FULL"`)
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, "KUBERNETES_STORAGE_FULL")
	f.k.storage = ""
	clear(f.loop.storageAsked)
	f.loop.round(ctx)
	if w := f.k.clusters[0].Workers; len(w) < 2 && w[0].DeletingAt.IsZero() {
		t.Errorf("a worker that did not join stays once there is room: %+v", w)
	}
	f.answers("GET", clusterPath, "", 200, `"storage":""`)
}

// A control plane that is down because its storage is full must not hide that, nor keep the storage from being looked at.
func TestKubernetesStorageOfAControlPlaneThatIsDown(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.states["k8s-prod"].Ready = false
	f.k.storage = domain.KubernetesStorageFull
	clear(f.loop.storageAsked)
	f.loop.round(context.Background())
	f.answers("GET", clusterPath, "", 200, `"storage":"FULL"`)
}

func TestKubernetesSaysWhyNoWorkerIsMade(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.k.noImage = true
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"workersWait":"IMAGE"`)
	f.k.imageErr = kubevirt.ErrWorkerImageLate
	f.loop.round(ctx)
	f.answers("GET", "/kubernetes-clusters", "", 200, `"workersWait":"IMAGE_FAILED"`)
	f.k.imageErr = errors.New("away") // says nothing about the image
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"workersWait":"IMAGE_FAILED"`)
	f.k.noImage, f.k.imageErr = false, nil
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"workersWait":""`)
}

func TestKubernetesRequestsWakeTheLoop(t *testing.T) {
	f := newKubernetesFixture(t)
	woken := func(what string) {
		t.Helper()
		select {
		case <-f.loop.woken:
		default:
			t.Errorf("%s does not wake the loop", what)
		}
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 201, "")
	woken("create")
	f.k.states["k8s-prod"] = &domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0"}
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	woken("worker count")
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	woken("upgrade")
	f.expect("DELETE", clusterPath, "", 202, "")
	woken("delete")
}

func TestSubnetWithKubernetesCluster(t *testing.T) {
	f := newKubernetesFixture(t)
	f.store.deleteSubnetErr = storepkg.ErrSubnetHasKubernetes
	f.expect("DELETE", "/networks/platform-app/subnets/platform-app-a", "", 409, "SUBNET_HAS_KUBERNETES_CLUSTERS")
}

func TestKubernetesUnavailable(t *testing.T) {
	health := func(f lbFixture) string {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/health", nil))
		if w.Code != 200 {
			t.Errorf("health answers %d", w.Code)
		}
		return w.Body.String()
	}
	f := newKubernetesFixture(t)
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":true`) || !strings.Contains(got, `"kubernetesVersions":["v1.37.0","v1.36.0"]`) {
		t.Errorf("with Kamaji: %s", got)
	}
	f.k.missing = true
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("without Kamaji: %s", got)
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 409, "KUBERNETES_UNAVAILABLE")
	f.k.missing, f.k.askErr = false, errors.New("forbidden")
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("when it cannot be asked: %s", got)
	}
	f.k.askErr = nil
	f.deps.Kubernetes.Versions = nil
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) || !strings.Contains(got, `"kubernetesVersions":[]`) {
		t.Errorf("turned off: %s", got)
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 409, "KUBERNETES_UNAVAILABLE")
	plain := newLBFixture(t, nil)
	if got := health(plain); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("without a cluster: %s", got)
	}
	plain.expect("GET", "/kubernetes-clusters", "", 409, "KUBERNETES_UNAVAILABLE")
}

// While the control plane cannot be read a cluster is shown as unknown, not as being made, and what depends on its state
// is refused. Deleting does not depend on it.
func TestKubernetesStateUnreadable(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.stateErr = errors.New("no connection")
	f.loop.setStorage("k8s-prod", domain.KubernetesStorageFull)
	f.loop.setHeld("k8s-prod", &domain.KubernetesMaintenance{Script: "restore-cluster.sh"})
	for _, path := range []string{"/kubernetes-clusters", clusterPath} { // what the loop knows is told all the same
		for _, kept := range []string{`"storage":"` + domain.KubernetesStorageFull, `"maintenance":{`, `"access":{`} {
			f.answers("GET", path, "", 200, kept)
		}
	}
	f.loop.setHeld("k8s-prod", nil)
	for _, path := range []string{"/kubernetes-clusters", clusterPath} {
		f.answers("GET", path, "", 200, `"status":"Unknown"`)
		f.answers("GET", path, "", 200, `"workerCountChange":"none"`)
	}
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 502, "KUBERNETES_STATUS_UNAVAILABLE")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":5}`, 502, "KUBERNETES_STATUS_UNAVAILABLE")
	if k := f.k.clusters[0]; k.Version != "v1.36.0" || k.WorkerCount == 5 {
		t.Errorf("changed all the same: %+v", k)
	}
	f.answers("DELETE", clusterPath, "", 202, `"status":"Deleting"`)
	f.answers("GET", clusterPath, "", 200, `"status":"Deleting"`)
}
