package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	"github.com/vldskj/fjord-cloud/backend/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func (f *fakeKubernetes) worker(id string) *domain.KubernetesWorker {
	for i := range f.clusters {
		for j := range f.clusters[i].Workers {
			if w := &f.clusters[i].Workers[j]; w.ID == id {
				return w
			}
		}
	}
	return &domain.KubernetesWorker{}
}

func (f *fakeKubernetes) ChangeKubernetesWorkers(_ context.Context, read domain.KubernetesCluster, add int, remove []string) (domain.KubernetesCluster, error) {
	i := slices.IndexFunc(f.clusters, func(k domain.KubernetesCluster) bool { return k.ID == read.ID })
	k := &f.clusters[i]
	if k.Version != read.Version || k.WorkerCount != read.WorkerCount {
		return domain.KubernetesCluster{}, store.ErrKubernetesChanged
	}
	k.Workers = slices.Clone(k.Workers)
	for _, id := range remove {
		f.worker(id).DeletingAt = time.Now()
	}
	for range add {
		f.made++
		k.Workers = append(k.Workers, domain.KubernetesWorker{ID: fmt.Sprintf("w%d", f.made), Version: k.Version, CreatedAt: time.Now()})
	}
	return *k, nil
}
func (f *fakeKubernetes) SetKubernetesWorkerReplacing(ctx context.Context, read domain.KubernetesCluster, id string, replacing bool) (domain.KubernetesCluster, error) {
	f.noteSave(ctx)
	return f.change(read.ProjectID, read.ID, func(k *domain.KubernetesCluster) error {
		if k.Deleting {
			return store.ErrKubernetesDeleting
		}
		w := f.worker(id)
		if w.ID == "" {
			return store.ErrKubernetesWorkerNotFound
		}
		if !w.DeletingAt.IsZero() {
			return store.ErrKubernetesWorkerLeaving
		}
		w.Replacing = replacing
		return nil
	})
}
func (f *fakeKubernetes) SetKubernetesWorkerNode(_ context.Context, id string, joined, ready bool) error {
	w := f.worker(id)
	w.Joined, w.Ready = w.Joined || joined, ready
	return nil
}
func (f *fakeKubernetes) DeleteKubernetesWorker(_ context.Context, id string) error {
	for i := range f.clusters {
		f.clusters[i].Workers = slices.DeleteFunc(slices.Clone(f.clusters[i].Workers), func(w domain.KubernetesWorker) bool { return w.ID == id })
	}
	return f.call("forget " + id)
}

func (f *fakeKubernetes) SetKubernetesNetwork(_ context.Context, id string) error {
	for i := range f.clusters {
		f.clusters[i].HasNetwork = f.clusters[i].HasNetwork || f.clusters[i].ID == id
	}
	return nil
}

func (f *fakeKubernetes) InstallNetwork(context.Context, string) error {
	return errors.Join(f.networkErr, f.call("network"))
}
func (f *fakeKubernetes) Nodes(_ context.Context, _ string, names []string) (map[string]bool, error) {
	if f.whileAsked != nil {
		f.whileAsked()
		f.whileAsked = nil
	}
	found := map[string]bool{}
	for _, name := range names {
		if ready, ok := f.nodes[name]; ok {
			found[name] = ready
		}
	}
	return found, f.nodesErr
}
func (f *fakeKubernetes) NewJoinToken(_ context.Context, _, worker string) (string, string, error) {
	return "abcdef.0123456789abcdef", "sha256:0", f.call("token " + worker)
}
func (f *fakeKubernetes) DeleteJoinTokens(_ context.Context, _, worker string) error {
	return errors.Join(f.tenantErr, f.call("untoken "+worker))
}
func (f *fakeKubernetes) Drain(_ context.Context, _, node string) (int, error) {
	if f.onDrain != nil {
		return 0, f.onDrain()
	}
	return f.podsLeft, errors.Join(f.tenantErr, f.call("drain "+node))
}
func (f *fakeKubernetes) DeleteNode(_ context.Context, _, node string) error {
	if f.tenantErr == nil {
		delete(f.nodes, node)
	}
	return errors.Join(f.tenantErr, f.call("unnode "+node))
}

// fakeWorkers has the methods whose names the store or the control planes have too.
type fakeWorkers struct{ *fakeKubernetes }

func (f fakeWorkers) ImageReady(context.Context) (bool, error) { return !f.noImage, f.imageErr }
func (f fakeWorkers) Create(_ context.Context, w kubevirt.KubernetesWorker, join kubevirt.KubernetesWorkerJoin) error {
	if w.ID != join.NodeName || join.PrivateIP == "" || w.Subnet.ID == "" {
		return errors.New("incomplete worker")
	}
	f.vms[w.ID] = join.Version
	if f.createErr != nil {
		f.unfinished[w.ID] = true
		return f.createErr
	}
	return f.call("vm " + w.ID + " " + join.Version)
}
func (f fakeWorkers) Exists(_ context.Context, id string) (vm, disk, finished bool, err error) {
	_, ok := f.vms[id]
	return ok, ok || f.diskStays, ok && !f.unfinished[id], nil
}
func (f fakeWorkers) WithoutRoom(context.Context, string) ([]string, error) { return f.noRoom, nil }
func (f fakeWorkers) Delete(_ context.Context, id string) error {
	delete(f.vms, id)
	delete(f.unfinished, id)
	return f.call("unvm " + id)
}

// calls leaves out what every round does.
func (f kubernetesFixture) wantWorkerCalls(what string, want ...string) {
	f.t.Helper()
	f.loop.round(context.Background())
	f.k.calls = slices.DeleteFunc(f.k.calls, func(c string) bool { return strings.HasPrefix(c, "apply ") || strings.HasPrefix(c, "link ") })
	f.wantCalls(what, want...)
}

func TestKubernetesWorkersJoinAndLeave(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.noImage = true
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.wantWorkerCalls("without the image", "network")
	f.k.noImage = false
	f.wantWorkerCalls("both", "token w1", "vm w1 v1.36.0", "token w2", "vm w2 v1.36.0")
	f.wantWorkerCalls("while they start", []string{}...)
	f.k.nodes["w1"] = false
	f.wantWorkerCalls("one joined", "untoken w1")
	f.k.nodes["w1"], f.k.nodes["w2"] = true, true
	f.wantWorkerCalls("the other too", "untoken w2")
	if w := f.k.worker("w1"); !w.Joined || !w.Ready {
		t.Errorf("worker %+v", w)
	}

	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("marked", []string{}...)
	f.k.podsLeft = 3
	f.wantWorkerCalls("pods leave", "drain w2")
	f.k.podsLeft = 0
	f.wantWorkerCalls("empty", "drain w2", "untoken w2", "unnode w2", "unvm w2", "forget w2")
	f.wantWorkerCalls("settled", []string{}...)
}

// A user's cluster may answer slowly, and its number of workers or version may change meanwhile.
func TestKubernetesWorkersFollowAChangeMadeMeanwhile(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 202, "")
	f.k.whileAsked = func() { f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "") }
	f.wantWorkerCalls("wanted again", []string{}...)
	if w := f.k.worker("w1"); !w.DeletingAt.IsZero() {
		t.Error("a worker that is wanted again leaves")
	}
	f.wantWorkerCalls("settled", []string{}...)

	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":3}`, 202, "")
	f.k.whileAsked = func() { f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "") }
	f.wantWorkerCalls("no longer wanted", []string{}...)
	if n := len(f.k.clusters[0].Workers); n != 1 {
		t.Errorf("%d workers", n)
	}
}

// withWorker adds a worker that is ready, and forgets the calls for it.
func (f kubernetesFixture) withWorker() kubernetesFixture {
	f.t.Helper()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(context.Background())
	f.k.nodes["w1"] = true
	f.loop.round(context.Background())
	f.k.calls = nil
	return f
}

func TestKubernetesUsersCannotKeepAWorker(t *testing.T) {
	no := errors.New("a webhook says no")
	for name, refuse := range map[string]func(f *fakeKubernetes){
		"changes are refused":       func(f *fakeKubernetes) { f.tenantErr = no },
		"nodes cannot be read":      func(f *fakeKubernetes) { f.nodesErr = no },
		"the api server is stopped": func(f *fakeKubernetes) { f.states["k8s-prod"].Ready = false },
	} {
		f := newKubernetesFixture(t).up().withWorker()
		f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 202, "")
		f.loop.round(context.Background())
		refuse(f.k)
		f.loop.round(context.Background())
		if len(f.k.vms) != 1 {
			t.Errorf("%s: the pods got no time to leave", name)
		}
		f.k.worker("w1").DeletingAt = time.Now().Add(-domain.KubernetesDrainTimeout)
		f.k.diskStays = true
		f.loop.round(context.Background())
		if len(f.k.vms) != 0 || len(f.k.clusters[0].Workers) != 1 {
			t.Errorf("%s: the vm stays, or its record went before the disk", name)
		}
		f.k.diskStays = false
		if f.k.tenantErr != nil {
			f.loop.round(context.Background())
			if len(f.k.clusters[0].Workers) != 1 {
				t.Errorf("%s: gives up on the node at once", name)
			}
			f.k.worker("w1").DeletingAt = time.Now().Add(-2 * domain.KubernetesDrainTimeout)
		}
		f.loop.round(context.Background())
		if len(f.k.clusters[0].Workers) != 0 {
			t.Errorf("%s: the record stays", name)
		}
	}
}

func TestKubernetesSilentClusterIsAskedOncePerRound(t *testing.T) {
	f := newKubernetesFixture(t).up()
	late := time.Now().Add(-domain.KubernetesDrainTimeout)
	for _, id := range []string{"w1", "w2", "w3"} {
		f.k.vms[id] = "v1.36.0"
		f.k.clusters[0].Workers = append(f.k.clusters[0].Workers, domain.KubernetesWorker{ID: id, Joined: true, DeletingAt: late})
	}
	f.k.states["k8s-prod"].Ready = false
	f.k.tenantErr = errors.New("timeout")
	f.wantWorkerCalls("all vms go", "unvm w1", "unnode w1", "unvm w2", "unvm w3")
	if len(f.k.clusters[0].Workers) != 3 {
		t.Error("the nodes are given up at once")
	}
	f.k.tenantErr = nil
	f.wantWorkerCalls("it answers again", "unvm w1", "unnode w1", "forget w1", "unvm w2", "unnode w2", "forget w2", "unvm w3", "unnode w3", "forget w3")
}

func TestKubernetesPodNetworkIsMadeOnce(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.networkErr = errors.New("a webhook says no")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("workers come without it", "network", "token w1", "vm w1 v1.36.0")
	f.k.networkErr = nil
	f.wantWorkerCalls("tried again", "network")
	_, _, _, _, f.loop, _, _, _, _ = NewRouterWithSyncs(f.deps)
	f.wantWorkerCalls("not again after a restart: the users may have removed it", []string{}...)
}

func TestKubernetesUnfinishedWorkerIsMadeAnew(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.createErr = errors.New("no secret")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("the vm is made, its secret is not", "network", "token w1")
	f.k.createErr = nil
	f.k.diskStays = true
	f.wantWorkerCalls("it goes", "unvm w1")
	f.wantWorkerCalls("its disk is still there", "unvm w1")
	f.k.diskStays = false
	f.wantWorkerCalls("and comes", "token w1", "vm w1 v1.36.0")
}

// What the loop reports of a user's cluster that does not work must not keep a restored database from being used, and
// what it reports of ours must.
func TestKubernetesBrokenClusterDoesNotHoldUpARestore(t *testing.T) {
	broken := map[string]int{"it refuses": 403, "it knows no login": 401, "it fails": 500, "it has no nodes": 404}
	for name, status := range broken {
		for _, tenant := range []bool{true, false} {
			f := newKubernetesFixture(t).up().withWorker()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			t.Cleanup(server.Close)
			readonly.Enable("kubernetes sync")
			t.Cleanup(readonly.Disable)
			client, err := dynamic.NewForConfig(readonly.Wrap(&rest.Config{Host: server.URL}, tenant))
			if err != nil {
				t.Fatal(err)
			}
			_, f.k.nodesErr = client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).Get(context.Background(), "w1", metav1.GetOptions{})
			var out logBuffer
			log.SetOutput(&out)
			f.loop.round(context.Background())
			readonly.Summarize()
			log.SetOutput(os.Stderr)
			readonly.Disable()
			if f.k.nodesErr == nil || strings.Contains(out.String(), "the list is complete") != tenant || strings.Contains(out.String(), "cannot be done: kubernetes sync") != tenant {
				t.Errorf("%s, a user's %v: %v\n%s", name, tenant, f.k.nodesErr, &out)
			}
		}
	}
}

func TestTenantErrorIsOneShortLine(t *testing.T) {
	got := tenantError(errors.New("denied\n2026/12/26 kubeconfig was handed out" + strings.Repeat("x", 1<<20))).Error()
	if strings.Contains(got, "\n") || len(got) > 400 || !strings.Contains(got, "denied") {
		t.Errorf("%d %.100s", len(got), got)
	}
}

func TestKubernetesWorkersUpgrade(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(ctx)
	f.k.nodes["w1"] = true
	f.loop.round(ctx)
	f.k.calls = nil
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	f.wantWorkerCalls("the control plane is still old", []string{}...)
	f.k.states["k8s-prod"].Version = "v1.37.0"
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)
	f.wantWorkerCalls("a new worker", "token w2", "vm w2 v1.37.0")
	f.wantWorkerCalls("the old one waits", []string{}...)
	f.k.nodes["w2"] = true
	f.wantWorkerCalls("the new one is ready", "untoken w2")
	f.wantWorkerCalls("the old one goes", "drain w1", "untoken w1", "unnode w1", "unvm w1", "forget w1")
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)
}

func TestKubernetesClusterGoesAfterItsWorkers(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(context.Background())
	f.expect("DELETE", clusterPath, "", 202, "")
	f.k.calls = nil
	f.k.fail = "unvm"
	f.wantWorkerCalls("the vm stays, so all else must", []string{}...)
	f.k.fail = ""
	f.k.vms["w1"] = "v1.36.0"
	ip := f.k.clusters[0].PrivateIP
	f.wantWorkerCalls("all", "unvm w1", "forget w1", "unlink "+ip, "delete k8s-prod", "forget k8s-prod")
}

// Workers that a cluster keeps from being looked at are told of on the list, which is complete all the same.
func TestWorkersThatAreNotLookedAtAreOnTheList(t *testing.T) {
	for want, change := range map[string]func(f kubernetesFixture){
		"the storage is full":            func(f kubernetesFixture) { f.k.storage = domain.KubernetesStorageFull },
		"the control plane is not ready": func(f kubernetesFixture) { f.k.states["k8s-prod"].Ready = false },
		"":                               func(f kubernetesFixture) { *f.k.states["k8s-prod"] = domain.KubernetesControlPlaneState{} }, // still being made
	} {
		for _, listing := range []bool{true, false} {
			f := newKubernetesFixture(t).up().withWorker()
			change(f)
			clear(f.loop.storageAsked)
			if listing {
				readonly.Enable("kubernetes sync")
				t.Cleanup(readonly.Disable)
			}
			var out logBuffer
			log.SetOutput(&out)
			f.loop.round(t.Context())
			readonly.Summarize()
			log.SetOutput(os.Stderr)
			readonly.Disable()
			got := out.String()
			if strings.Contains(got, "the list is complete") != listing || strings.Contains(got, "workers were not looked at: "+want) != (listing && want != "") {
				t.Errorf("%q, listing %v: %s", want, listing, got)
			}
		}
	}
}

// A user's cluster that uses up all the time is what failed, and not what comes after it.
func TestASlowClusterIsTheOnlyFailure(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	ctx, cancel := context.WithCancel(t.Context())
	k := f.k.clusters[0]
	k.Workers = append(k.Workers, k.Workers[0])
	for i := range k.Workers {
		k.Workers[i].Joined, k.Workers[i].DeletingAt = true, time.Now()
	}
	f.k.nodes[k.Workers[0].ID] = true
	drains := 0
	f.k.onDrain = func() error { drains++; cancel(); return errors.New("slow") }
	if err := f.loop.workers(ctx, k, k.Version); err == nil || err.Error() != `"slow"` || drains != 1 {
		t.Errorf("%d drains, %v", drains, err)
	}
}

// longAgo makes the loop think that it has seen the workers as they are for longer than a broken one is waited for.
func (f kubernetesFixture) longAgo(ids ...string) {
	f.t.Helper()
	f.ago(domain.KubernetesRepairTimeout+time.Second, ids...)
}

// ago moves the time since which workers have been as they are back by that long.
func (f kubernetesFixture) ago(d time.Duration, ids ...string) {
	f.t.Helper()
	for _, id := range ids {
		seen, ok := f.loop.seen[id]
		if !ok {
			f.t.Fatalf("%s was not seen", id)
		}
		seen.since = seen.since.Add(-d)
		f.loop.seen[id] = seen
	}
}

// withTwoWorkers adds two workers that have been ready for long.
func (f kubernetesFixture) withTwoWorkers() kubernetesFixture {
	f.t.Helper()
	f.withWorker()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.loop.round(context.Background())
	f.k.nodes["w2"] = true
	f.loop.round(context.Background())
	f.longAgo("w1", "w2")
	f.k.calls = nil
	return f
}

func TestKubernetesBrokenWorkerIsReplaced(t *testing.T) {
	f := newKubernetesFixture(t).up().withTwoWorkers()
	f.k.nodes["w2"] = false
	f.wantWorkerCalls("it may come back", []string{}...)
	f.longAgo("w2")
	f.k.podsLeft = 3 // its kubelet does not say that they have gone
	f.wantWorkerCalls("another comes at once", "token w3", "vm w3 v1.36.0")
	f.wantWorkerCalls("its vm goes before its node", "unvm w2", "untoken w2", "unnode w2", "forget w2")
	f.k.nodes["w3"] = true
	f.wantWorkerCalls("the other joins", "untoken w3")
	f.wantWorkerCalls("settled", []string{}...)
	if _, ok := f.loop.seen["w2"]; ok {
		t.Error("a worker that is gone is remembered")
	}
}

// What the loop could not see does not count, as broken or as fine.
func TestKubernetesWorkersAreNotReplacedForTimeNobodyLooked(t *testing.T) {
	for name, away := range map[string]func(f *kubernetesFixture){
		"the API was down, or its database was restored": func(f *kubernetesFixture) { _, _, _, _, f.loop, _, _, _, _ = NewRouterWithSyncs(f.deps) },
		"the cluster could not be asked": func(f *kubernetesFixture) {
			for id, seen := range f.loop.seen {
				seen.last = seen.last.Add(-kubernetesUnseen - time.Second)
				f.loop.seen[id] = seen
			}
		},
	} {
		f := newKubernetesFixture(t).up().withTwoWorkers()
		f.k.nodes["w2"] = false
		f.loop.round(t.Context())
		away(&f)
		f.k.calls = nil
		f.wantWorkerCalls(name, []string{}...)
		f.longAgo("w2")
		f.wantWorkerCalls(name+": the other is only just known to be fine", []string{}...)
		f.longAgo("w1")
		f.wantWorkerCalls(name+": now it is known", "token w3", "vm w3 v1.36.0")
	}
}

// With many clusters that do not answer a round takes minutes, which is no time that nobody looked.
func TestKubernetesBrokenWorkerIsReplacedThoughRoundsAreSlow(t *testing.T) {
	f := newKubernetesFixture(t).up().withTwoWorkers()
	f.k.nodes["w2"] = false
	f.loop.round(t.Context())
	f.longAgo("w2")
	for id, seen := range f.loop.seen {
		seen.last = seen.last.Add(-5 * time.Minute)
		f.loop.seen[id] = seen
	}
	f.loop.roundTook = 5 * time.Minute
	f.k.calls = nil
	f.wantWorkerCalls("it is replaced", "token w3", "vm w3 v1.36.0")
}

func TestKubernetesWorkersThatAreOnTheirWayBackStay(t *testing.T) {
	f := newKubernetesFixture(t).up().withTwoWorkers()
	f.k.nodes["w1"], f.k.nodes["w2"] = false, false
	f.loop.round(t.Context())
	f.longAgo("w1", "w2")
	f.wantWorkerCalls("all are away", []string{}...)
	f.k.nodes["w1"] = true
	f.wantWorkerCalls("one is back first", []string{}...)
	f.k.nodes["w2"] = true
	f.wantWorkerCalls("and the other", []string{}...)
}

// A worker takes its time to join, which does not make it a broken one when it does.
func TestKubernetesWorkerThatJoinedLateIsNotBroken(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	f.longAgo("w1")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.loop.round(t.Context())
	f.loop.round(t.Context())
	if _, ok := f.loop.seen["w2"]; ok {
		t.Error("a worker that has yet to join was seen")
	}
	f.k.calls = nil
	f.k.nodes["w2"] = false
	f.wantWorkerCalls("joined", "untoken w2")
	f.wantWorkerCalls("not ready yet", []string{}...)
}

// The VM of a worker on a dead host does not go. It is asked to for as long as it is there, and others do not wait.
func TestKubernetesWorkerThatCannotGoHoldsUpNoOther(t *testing.T) {
	f := newKubernetesFixture(t).up().withTwoWorkers()
	f.k.nodes["w2"] = false
	f.loop.round(t.Context())
	f.longAgo("w2")
	f.loop.round(t.Context())
	f.k.nodes["w3"] = true
	f.k.diskStays = true
	f.loop.round(t.Context())
	f.k.calls = nil
	f.wantWorkerCalls("it does not go", "unvm w2")
	f.longAgo("w3")
	f.k.nodes["w1"] = false
	f.loop.round(t.Context())
	f.longAgo("w1")
	f.k.calls = nil
	f.wantWorkerCalls("another broke, and waits", "unvm w2")
	f.k.worker("w2").DeletingAt = time.Now().Add(-domain.KubernetesLeaveTimeout)
	f.loop.round(t.Context())
	if f.k.worker("w1").DeletingAt.IsZero() || f.k.worker("w4").ID == "" {
		t.Errorf("not replaced: %+v", f.k.clusters[0].Workers)
	}
	f.k.calls = nil
	f.loop.round(t.Context())
	if !slices.Contains(f.k.calls, "unvm w2") || f.k.worker("w2").ID == "" {
		t.Errorf("the one that cannot go was given up: %q", f.k.calls)
	}
	f.k.diskStays = false
	f.loop.round(t.Context())
	if f.k.worker("w2").ID != "" {
		t.Error("it stays once its vm is gone")
	}
}

func TestKubernetesOnlyWorkerThatBrokeIsTold(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	const told = `"reason":"ALONE"`
	silent := func(what string) {
		t.Helper()
		if got, _ := json.Marshal(f.expect("GET", clusterPath, "", 200, "")); strings.Contains(string(got), told) {
			t.Errorf("%s: %s", what, got)
		}
	}
	f.longAgo("w1")
	silent("it is fine")
	f.k.nodes["w1"] = false
	f.loop.round(t.Context())
	silent("it may come back")
	f.longAgo("w1")
	f.answers("GET", clusterPath, "", 200, told)
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.k.worker("w1").Reason = "" // which only the fake store keeps
	silent("one more is asked for")
}

// The page of a cluster is read while the loop runs.
func TestKubernetesOnlyWorkerIsExplainedDuringARound(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	k := f.k.clusters[0]
	k.WorkerCount = 1
	k.Workers = slices.Clone(k.Workers)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			f.loop.explainAlone(&k)
		}
	}()
	for range 20 {
		f.loop.round(t.Context())
	}
	<-done
}

func TestKubernetesWorkerIsReplacedWhenAsked(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	const replace = clusterPath + "/workers/w1/replace"
	f.answers("POST", replace, "", 202, `"replacing":true`)
	f.wantWorkerCalls("a new one first", "token w2", "vm w2 v1.36.0")
	f.expect("POST", replace, "", 202, "")
	f.wantWorkerCalls("asked twice", []string{}...)
	f.answers("DELETE", replace, "", 202, `"replacing":false`)
	f.wantWorkerCalls("not after all", []string{}...)
	f.wantWorkerCalls("the new one goes", "untoken w2", "unvm w2", "forget w2")
	f.expect("POST", replace, "", 202, "")
	f.wantWorkerCalls("again", "token w3", "vm w3 v1.36.0")
	f.k.nodes["w3"] = true
	f.wantWorkerCalls("it is ready", "untoken w3")
	f.expect("DELETE", replace, "", 409, "KUBERNETES_WORKER_BUSY")
	f.expect("POST", replace, "", 409, "KUBERNETES_WORKER_BUSY")
	f.wantWorkerCalls("and takes the place", "drain w1", "untoken w1", "unnode w1", "unvm w1", "forget w1")
	f.wantWorkerCalls("settled", []string{}...)
	f.expect("POST", replace, "", 404, "KUBERNETES_WORKER_NOT_FOUND")
}

func TestKubernetesOnlyWorkerIsReplacedThoughItIsNotReady(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	f.k.nodes["w1"] = false
	f.loop.round(t.Context())
	f.expect("POST", clusterPath+"/workers/w1/replace", "", 202, "")
	f.k.podsLeft = 1
	f.ago(2*time.Minute, "w1")
	f.wantWorkerCalls("the new one does not wait", "token w2", "vm w2 v1.36.0")
	f.wantWorkerCalls("the pods get their time, as it may not be broken", "drain w1")
	f.longAgo("w1")
	f.wantWorkerCalls("it is", "unvm w1", "untoken w1", "unnode w1", "forget w1")
}

func TestKubernetesWorkerStaysUntilThereCanBeAnother(t *testing.T) {
	f := newKubernetesFixture(t).up().withWorker()
	f.k.nodes["w1"] = false
	f.loop.round(t.Context())
	f.ago(2*time.Minute, "w1")
	f.expect("POST", clusterPath+"/workers/w1/replace", "", 202, "")
	f.k.calls, f.k.noImage = nil, true
	f.wantWorkerCalls("there is no image for workers yet", []string{}...)
	if !f.k.worker("w1").DeletingAt.IsZero() {
		t.Error("it goes without another in its place")
	}
	f.k.noImage = false
	f.wantWorkerCalls("now there is", "token w2", "vm w2 v1.36.0")
}

func TestKubernetesWorkerIsNotReplacedWhen(t *testing.T) {
	for want, change := range map[string]func(f kubernetesFixture){
		"KUBERNETES_UPGRADING":    func(f kubernetesFixture) { f.k.clusters[0].Version = "v1.37.0" },
		"KUBERNETES_NOT_RUNNING":  func(f kubernetesFixture) { f.k.states["k8s-prod"].Ready = false },
		"KUBERNETES_DELETING":     func(f kubernetesFixture) { f.k.clusters[0].Deleting = true },
		"KUBERNETES_STORAGE_FULL": func(f kubernetesFixture) { f.loop.setStorage("k8s-prod", domain.KubernetesStorageFull) },
	} {
		f := newKubernetesFixture(t).up().withWorker()
		change(f)
		f.expect("POST", clusterPath+"/workers/w1/replace", "", 409, want)
		if f.k.worker("w1").Replacing {
			t.Errorf("%s: it is all the same", want)
		}
	}
}
