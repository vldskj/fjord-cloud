package httpapi

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// brokenStore panics at what every loop reads first.
type brokenStore struct {
	Store
	reads *atomic.Int32
}

func (s brokenStore) broken() { s.reads.Add(1); panic("broken store") }

func (s brokenStore) ListAllLoadBalancers(context.Context) ([]domain.LoadBalancer, error) {
	s.broken()
	return nil, nil
}
func (s brokenStore) ListAllContainers(context.Context) ([]domain.Container, error) {
	s.broken()
	return nil, nil
}
func (s brokenStore) ListAllSecurityGroups(context.Context) ([]domain.SecurityGroupDetail, error) {
	s.broken()
	return nil, nil
}
func (s brokenStore) ListDeletingVirtualMachines(context.Context) ([]domain.VirtualMachine, error) {
	s.broken()
	return nil, nil
}
func (s brokenStore) ListVPCsWithSubnets(context.Context) (map[string]string, error) {
	s.broken()
	return nil, nil
}
func (s brokenStore) ListNetworksWithoutDNS(context.Context) ([]domain.Network, error) {
	s.broken()
	return nil, nil
}

type brokenKubernetes struct {
	*fakeKubernetes
	reads *atomic.Int32
}

func (s brokenKubernetes) ListAllKubernetesClusters(context.Context) ([]domain.KubernetesCluster, error) {
	s.reads.Add(1)
	panic("broken store")
}

type noneReady struct{}

func (noneReady) ReadyFloatingIPs(context.Context) (map[string]bool, error) { return nil, nil }

func (noneReady) FloatingIPsToRoute(context.Context) (map[string]bool, error) { return nil, nil }

// brokenRoutes panics when asked what lacks its route.
type brokenRoutes struct {
	noneReady
	reads *atomic.Int32
}

func (b brokenRoutes) FloatingIPsToRoute(context.Context) (map[string]bool, error) {
	b.reads.Add(1)
	panic("broken routes")
}

// A round that panics ends there. The loop goes on, and not any sooner than it would have.
func TestALoopOutlivesAPanic(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	const every = 100 * time.Millisecond
	for name, run := range map[string]func(ctx context.Context, reads *atomic.Int32){
		"load balancers": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, loop, _, _, _, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"dns": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store, deps.VPCDNS = brokenStore{f.store, reads}, true
			_, _, loop, _, _, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"containers": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, loop, _, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"kubernetes": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			k := &fakeKubernetes{}
			deps.Kubernetes = &Kubernetes{Store: brokenKubernetes{k, reads}, ControlPlanes: k, Tenants: k, Workers: fakeWorkers{k}, Links: k, Versions: []string{"v1.37.0"}}
			_, _, _, _, loop, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"vm delete": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, _, _, loop, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"subnet guard": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, _, _, _, loop, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"security groups": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, _, _, _, _, _, loop := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"floating ips": func(ctx context.Context, reads *atomic.Int32) {
			loop := &FloatingIPSync{ready: noneReady{}, locks: &vpcLocks{}, list: func(context.Context) ([]domain.FloatingIPNetwork, error) {
				reads.Add(1)
				panic("broken list")
			}}
			loop.Run(ctx, every, time.Hour)
		},
		"floating ip routes": func(ctx context.Context, reads *atomic.Int32) {
			(&FloatingIPSync{ready: brokenRoutes{reads: reads}, locks: &vpcLocks{}, list: func(context.Context) ([]domain.FloatingIPNetwork, error) {
				return nil, nil
			}}).Run(ctx, time.Hour, every)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*every+every/2)
			defer cancel()
			var reads atomic.Int32
			run(ctx, &reads)
			if n := reads.Load(); n < 3 || n > 5 {
				t.Errorf("%d rounds in the time of 4", n)
			}
		})
	}
}

// brokenFor panics at one VM's deletion.
type brokenFor struct {
	*recordingProvisioner
	id string
}

func (p brokenFor) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if vm.ID == p.id {
		panic("broken VM")
	}
	return p.recordingProvisioner.DeleteVirtualMachine(ctx, vm)
}

// One VM that panics is a failure of its own: the others get their turn, and its locks are let go.
func TestOnePanicDoesNotHoldTheOthersUp(t *testing.T) {
	var out logBuffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	for _, id := range []string{"one", "two"} {
		f.store.vms = append(f.store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", SubnetID: "a", Status: domain.VirtualMachineDeleting})
	}
	f.deps.Provisioner = brokenFor{f.vms, "one"}
	f.deps.Store = &lockedStore{fakeCatalogStore: f.store} // both are tried at once
	f.deps.StatusReader = fakeStatusReader{}
	_, _, _, _, _, loop, _, _, _ := NewRouterWithSyncs(f.deps)
	for range 2 {
		loop.round(t.Context())
		loop.settle()
	}
	loop.round(t.Context()) // tells how the tries went
	loop.settle()
	if len(f.store.vms) != 1 || f.store.vms[0].ID != "one" {
		t.Errorf("left: %+v", f.store.vms)
	}
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	for locks, name := range map[*vpcLocks]lockName{loop.vmLocks: vmLock("platform", "one"), loop.locks: vpcLock("platform-app")} {
		unlock, err := locks.lock(ctx, name)
		if err != nil {
			t.Fatalf("%v is still locked", name)
		}
		unlock()
	}
	// It is told as a failure that goes on, with one stack.
	if text := out.String(); strings.Count(text, "vm one: panic: broken VM") != 1 || strings.Count(text, "[running]:") != 1 || strings.Contains(text, "no longer fails") {
		t.Errorf("logged %s", text)
	}
	f.deps.Provisioner.(brokenFor).recordingProvisioner.deletedVMs = nil
	loop.provisioner = f.vms
	loop.now = func() time.Time { return time.Now().Add(time.Hour) } // past its pause
	loop.round(t.Context())
	loop.settle()
	if loop.round(t.Context()); len(f.store.vms) != 0 || !strings.Contains(out.String(), "no longer fails") {
		t.Errorf("once it works: %+v", f.store.vms)
	}
}

// What a panicking round did not get to is neither over nor forgotten.
func TestAPanickedRoundEndsNoFailure(t *testing.T) {
	var out logBuffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	l := failureLog{loop: "loop", logged: map[string]time.Time{}}
	l.log(map[string]error{"one": context.Canceled})
	l.round(func() { panic("broken round") })
	if text := out.String(); strings.Contains(text, "no longer") || !strings.Contains(text, "loop: round: panic: broken round") || len(l.logged) != 2 {
		t.Errorf("logged %s", text)
	}
	l.round(func() { l.log(nil) })
	if len(l.logged) != 0 {
		t.Errorf("still failing: %v", l.logged)
	}
}

// A followed container whose step panics is tried again, and given up like one that fails.
func TestAFollowedContainerOutlivesAPanic(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	deps := f.deps
	var reads atomic.Int32
	deps.Store = brokenContainers{f.store, &reads}
	_, _, _, loop, _, _, _, _, _ := NewRouterWithSyncs(deps)
	loop.interval = time.Millisecond
	loop.follow(domain.Container{ID: "one", ProjectID: "platform", NetworkID: "n"})
	waitFor(t, "tried more than twice", func() bool { return reads.Load() > 2 })
	loop.mu.Lock()
	loop.followed["one"] = time.Time{}
	loop.mu.Unlock()
	waitFor(t, "no longer followed", func() bool {
		loop.mu.Lock()
		defer loop.mu.Unlock()
		_, going := loop.followed["one"]
		return !going
	})
}

type brokenContainers struct {
	Store
	reads *atomic.Int32
}

func (s brokenContainers) GetContainer(context.Context, string, string) (domain.Container, error) {
	s.reads.Add(1)
	panic("broken container")
}

// A panic in what a request reads at the same time ends the request alone, as net/http does for any other.
func TestAPanicInAParallelReadIsTheRequests(t *testing.T) {
	f := newContainerFixture(t)
	f.store.loadBalancers = []domain.LoadBalancer{{ID: "one", ProjectID: "platform", NetworkID: "platform-app"}}
	deps := f.deps
	deps.Store = brokenGroups{f.store}
	handler := NewRouterWithDependencies(deps)
	defer func() {
		if value, _ := recover().(string); !strings.HasPrefix(value, "broken groups\n") {
			t.Errorf("the handler's panic: %v", value)
		}
	}()
	request, _ := http.NewRequest("GET", "/api/v1/projects/platform/load-balancers", nil)
	handler.ServeHTTP(nopWriter{}, request)
}

type nopWriter struct{}

func (nopWriter) Header() http.Header         { return http.Header{} }
func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriter) WriteHeader(int)             {}

type brokenGroups struct{ Store }

func (brokenGroups) ListTargetSecurityGroups(context.Context, string, []string) (map[string][]domain.SecurityGroupDetail, error) {
	panic("broken groups")
}

// brokenVMDNS panics at one VM's DNS setting.
type brokenVMDNS struct {
	*recordingProvisioner
	id string
}

func (p brokenVMDNS) SetVirtualMachineDNS(ctx context.Context, vm domain.VirtualMachine, vpcDNS bool) error {
	if vm.ID == p.id {
		panic("broken VM")
	}
	return p.recordingProvisioner.SetVirtualMachineDNS(ctx, vm, vpcDNS)
}

// brokenVPC panics when the DNS server or a load balancer of the VPC "broken-app" is read by itself.
type brokenVPC struct{ *fakeCatalogStore }

func (s brokenVPC) GetVPCDNS(ctx context.Context, networkID string) (domain.VPCDNS, error) {
	if networkID == "broken-app" {
		panic("broken vpc")
	}
	return s.fakeCatalogStore.GetVPCDNS(ctx, networkID)
}

func (s brokenVPC) GetLoadBalancer(ctx context.Context, projectID, id string) (domain.LoadBalancer, error) {
	if projectID == "broken" {
		panic("broken load balancer")
	}
	return s.fakeCatalogStore.GetLoadBalancer(ctx, projectID, id)
}

// A VM or VPC that panics keeps no other from its DNS server.
func TestOnePanicDoesNotHoldTheOthersDNSUp(t *testing.T) {
	var out logBuffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	f.store.networks = append([]domain.Network{{ID: "broken-app", ProjectID: "broken", Name: "app", CIDR: "10.0.0.0/16", OVNVPCName: "fjord-vpc-broken-app"}}, f.store.networks...)
	f.store.subnets = append(f.store.subnets, domain.Subnet{ID: "b", ProjectID: "broken", NetworkID: "broken-app", Name: "b", Type: "private", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1"})
	for _, id := range []string{"one", "two"} {
		f.store.vms = append(f.store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", SubnetID: "a"})
	}
	f.deps.Provisioner = brokenVMDNS{f.vms, "one"}
	f.deps.Store = brokenVPC{f.store}
	f.restart()
	f.sync.round(t.Context())
	if got := strings.Join(f.vms.dnsCalls, ","); got != "two true" {
		t.Errorf("VMs told of their server: %q", got)
	}
	for _, want := range []string{"broken-app: panic: broken vpc", "vm one: panic: broken VM"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is not in %s", want, &out)
		}
	}
	f.vms.dnsCalls = nil
	if f.sync.round(t.Context()); len(f.vms.dnsCalls) != 0 {
		t.Errorf("told again: %v", f.vms.dnsCalls)
	}
}

// A load balancer that panics keeps no other from being written.
func TestOnePanicDoesNotHoldTheOtherLoadBalancersUp(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newLBFixture(t, func(*Dependencies) {}).withWeb()
	f.store.loadBalancers = append([]domain.LoadBalancer{{ID: "lb-broken", ProjectID: "broken", NetworkID: "broken-app"}}, f.store.loadBalancers...)
	deps := f.deps
	deps.Store = brokenVPC{f.store}
	_, loop, _, _, _, _, _, _, _ := NewRouterWithSyncs(deps) // which has written nothing yet
	loop.round(t.Context())
	if len(f.provisioner.loadBalancerCalls) == 0 {
		t.Error("the other was not written")
	}
}

// A container that panics as its next step is chosen keeps no other from its own.
func TestOnePanicDoesNotHoldTheOtherContainersUp(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	for _, id := range []string{"one", "two"} { // whose pods are lost
		f.store.containers = append(f.store.containers, domain.Container{ID: id, ProjectID: "platform", NetworkID: "platform-app", Launched: true, RestartPolicy: domain.RestartAlways})
	}
	_, _, _, loop, _, _, _, _, _ := NewRouterWithSyncs(f.deps)
	asked := 0
	loop.now = func() time.Time {
		if asked++; asked == 1 {
			panic("broken clock")
		}
		return time.Now()
	}
	loop.round(t.Context())
	if len(loop.retries) != 1 {
		t.Errorf("waits begun: %d", len(loop.retries))
	}
}

// The transport reads an upload's body in a goroutine of its own. A panic there is the failure of that upload.
func TestAPanicInAnUploadsBodyFailsTheUpload(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }))
	defer server.Close()
	body := &progressReader{reader: strings.NewReader("file"), size: 4, report: func(int) { panic("broken store") }}
	request, _ := http.NewRequest("POST", server.URL, body)
	request.ContentLength = 4
	response, err := http.DefaultClient.Do(request)
	if err == nil {
		response.Body.Close()
		t.Error("sent as if nothing had happened")
	}
}

type brokenDetach struct{ *fakeCatalogStore }

func (brokenDetach) GetFloatingIPOfTarget(context.Context, string, string, string) (domain.FloatingIP, error) {
	panic("broken floating ip")
}

// A request that panics while it takes a lock for its caller lets the lock go.
func TestAPanicWhileTakingALockLetsItGo(t *testing.T) {
	f := newContainerFixture(t)
	locks := &vpcLocks{}
	routes := floatingIPRoutes{store: brokenDetach{f.store}, locks: locks}
	vm := domain.VirtualMachine{ID: "platform-vm", ProjectID: "platform", SubnetID: f.store.subnets[0].ID}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic is not the request's any more")
			}
		}()
		_, _, _ = routes.lockForDelete(t.Context(), vm, loadBalancerRoutes{store: f.store})
	}()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	unlock, err := locks.lock(ctx, vpcLock(f.store.subnets[0].NetworkID))
	if err != nil {
		t.Fatal("the vpc is still locked")
	}
	unlock()
}

// brokenSecondRead panics when a load balancer or container is read again, under the lock.
type brokenSecondRead struct {
	*fakeCatalogStore
	reads *int
}

func (s brokenSecondRead) read() {
	if *s.reads++; *s.reads == 2 {
		panic("broken second read")
	}
}

func (s brokenSecondRead) GetLoadBalancer(context.Context, string, string) (domain.LoadBalancer, error) {
	s.read()
	return domain.LoadBalancer{ID: "one", NetworkID: "vpc"}, nil
}

func (s brokenSecondRead) GetContainer(context.Context, string, string) (domain.Container, error) {
	s.read()
	return domain.Container{ID: "one", NetworkID: "vpc"}, nil
}

func TestAPanicWhileReadingAgainLetsTheLockGo(t *testing.T) {
	request := httptest.NewRequest("DELETE", "/", nil)
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, chi.NewRouteContext()))
	for name, take := range map[string]func(Store, *vpcLocks){
		"load balancer": func(store Store, locks *vpcLocks) {
			_, _, _ = loadBalancerRoutes{store: store, locks: locks}.lock(request)
		},
		"container": func(store Store, locks *vpcLocks) {
			_, _, _ = containerRoutes{store: store, locks: locks}.lock(request)
		},
	} {
		locks, reads := &vpcLocks{}, 0
		func() {
			defer func() {
				if value := recover(); value != "broken second read" {
					t.Errorf("%s: %v", name, value)
				}
			}()
			take(brokenSecondRead{&fakeCatalogStore{}, &reads}, locks)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		if unlock, err := locks.lock(ctx, vpcLock("vpc")); err != nil {
			t.Errorf("%s: the vpc is still locked", name)
		} else {
			unlock()
		}
		cancel()
	}
}

// readOnlySummary says what the read-only list of loops says.
func readOnlySummary(t *testing.T, loops []string, run func()) string {
	t.Helper()
	var out logBuffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable(loops...)
	defer readonly.Disable()
	run()
	out.Reset()
	readonly.Summarize()
	return out.String()
}

// Whether a restored database is let at the cluster is decided on this list: a round that panicked has not looked.
func TestARoundThatPanickedLeavesTheReadOnlyListIncomplete(t *testing.T) {
	for _, broken := range []bool{true, false} {
		got := readOnlySummary(t, []string{"floating ip sync", "loop"}, func() {
			ctx, cancel := context.WithTimeout(t.Context(), patience)
			defer cancel()
			rounds := 0
			(&FloatingIPSync{ready: noneReady{}, locks: &vpcLocks{}, list: func(context.Context) ([]domain.FloatingIPNetwork, error) {
				if rounds++; rounds == 3 {
					cancel()
				}
				if broken {
					panic("broken list")
				}
				return nil, nil
			}}).Run(ctx, 10*time.Millisecond, time.Hour)
			l := failureLog{loop: "loop", logged: map[string]time.Time{}}
			l.round(func() {
				if broken {
					panic("broken round")
				}
				l.log(nil)
			})
		})
		if broken && !(strings.Contains(got, "NOT complete: floating ip sync: panic: broken list | loop: panic: broken round")) || !broken && !strings.Contains(got, "the list is complete") {
			t.Errorf("broken %v: %s", broken, got)
		}
	}
}

// brokenLists panics at a list that a round reads after it has already noted or done something.
type brokenLists struct {
	*fakeCatalogStore
	broken bool
}

func (s brokenLists) ListVPCDNS(ctx context.Context) ([]domain.VPCDNS, error) {
	if s.broken {
		panic("broken list")
	}
	return s.fakeCatalogStore.ListVPCDNS(ctx)
}

func (s brokenLists) ListAllLoadBalancers(ctx context.Context) ([]domain.LoadBalancer, error) {
	if s.broken {
		panic("broken list")
	}
	return s.fakeCatalogStore.ListAllLoadBalancers(ctx)
}

func (s brokenLists) ListAllVMSecurityGroups(ctx context.Context) ([]domain.VMSecurityGroups, error) {
	if s.broken {
		panic("broken list")
	}
	return s.fakeCatalogStore.ListAllVMSecurityGroups(ctx)
}

// What failed before a round that panics is not said to be over by it, in any loop that keeps its failures.
func TestAPanickedRoundOfALoopEndsNoFailure(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	f.deps.Store = brokenLists{f.store, true}
	_, lbs, dns, _, _, _, _, _, groups := NewRouterWithSyncs(f.deps)
	for name, loop := range map[string]struct {
		failures failureLog
		round    func(context.Context)
	}{
		"load balancers": {lbs.failures, lbs.round}, "dns": {dns.failures, dns.round}, "security groups": {groups.failures, groups.round},
	} {
		loop.failures.log(map[string]error{"one": context.Canceled})
		loop.failures.round(func() { loop.round(t.Context()) })
		if _, still := loop.failures.logged["one"]; !still || len(loop.failures.logged) != 2 {
			t.Errorf("%s: %v", name, loop.failures.logged)
		}
	}
}

// A panic anywhere in the work on one item is that item's failure, and is tried again as late as any other.
func TestAPanicInOneItemOfARound(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	var retries syncRetries
	now := time.Now()
	var tries, done atomic.Int32
	for range syncFailuresInARow + 1 {
		round := retries.begin(now)
		inGroups([]string{"look", "try", "good"}, func(string) string { return "one group" }, func(item string) {
			round.guard("look at "+item, func() {
				if item == "look" {
					panic("broken look")
				}
				_ = round.try("write "+item, func() error {
					if item == "try" {
						tries.Add(1)
						panic("broken write")
					}
					done.Add(1)
					return nil
				})
			})
		})
		if failures := round.end(); len(failures) != 2 || failures["look at look"] == nil || failures["write try"] == nil {
			t.Errorf("failures %v", failures)
		}
	}
	if tries.Load() != syncFailuresInARow || done.Load() != syncFailuresInARow+1 {
		t.Errorf("tried %d times, the other done %d times", tries.Load(), done.Load())
	}
}

// brokenGuards panics at what the network guard writes for all VPCs.
type brokenGuards struct {
	NetworkProvisioner
	synced []string
}

func (*brokenGuards) SyncNetworkGuards(context.Context) error { panic("broken guards") }
func (p *brokenGuards) SyncSubnetGuards(_ context.Context, name string) error {
	p.synced = append(p.synced, name)
	return nil
}

func TestAPanicInTheVPCsGuardsDoesNotHoldTheSubnetsUp(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	p := &brokenGuards{NetworkProvisioner: f.deps.NetworkProvisioner}
	f.deps.NetworkProvisioner = p
	_, _, _, _, _, _, loop, _, _ := NewRouterWithSyncs(f.deps)
	loop.round(t.Context())
	if len(p.synced) != 1 || len(loop.failures.logged) != 1 {
		t.Errorf("synced %v, failures %v", p.synced, loop.failures.logged)
	}
}

// brokenLogs panics as the logs are opened.
type brokenLogs struct{ ContainerCluster }

func (brokenLogs) Logs(context.Context, string, bool) (io.ReadCloser, error) { panic("broken logs") }

func TestAPanicWhileOpeningLogsIsTheirFailure(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	deps := f.deps
	deps.Containers = brokenLogs{f.deps.Containers}
	start := time.Now()
	stream, err := containerRoutes{store: f.store, deps: deps}.openLogs(t.Context(), "one", false)
	if stream != nil || err == nil || !strings.Contains(err.Error(), "broken logs") || time.Since(start) > patience {
		t.Errorf("%v %v after %v", stream, err, time.Since(start))
	}
}

// A panic in reads done at the same time goes on in the goroutine that waits for them.
func TestAPanicInReadsTogetherIsTheCallers(t *testing.T) {
	for name, read := range map[string]func(){
		"items": func() { readTogether([]int{1, 2}, func(*int) { panic("broken read") }) },
		"features": func() {
			(&clusterFeatures{known: map[string]bool{}}).read(t.Context(), map[string]func(context.Context) (bool, error){
				"one": func(context.Context) (bool, error) { panic("broken read") },
			})
		},
	} {
		func() {
			defer func() {
				if value, _ := recover().(string); !strings.HasPrefix(value, "broken read\n") {
					t.Errorf("%s: %q", name, value)
				}
			}()
			read()
		}()
	}
}

// panickingLineStore panics where the backup line reads first.
type panickingLineStore struct {
	BackupLineStore
	reads *atomic.Int32
}

func (s panickingLineStore) CurrentBackupWork(context.Context) (storepkg.LineWork, error) {
	s.reads.Add(1)
	panic("broken store")
}

// A panic in a round of the backup line is logged and ends the round; the line goes on.
func TestTheBackupLineOutlivesAPanic(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	reads := &atomic.Int32{}
	line := NewBackupLine(panickingLineStore{reads: reads}, newFakeMover(), fakeVolumeStates{}, &recordingProvisioner{}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { line.Run(ctx, 5*time.Millisecond); close(done) }()
	for reads.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(out.String(), "broken store") {
		t.Fatalf("not logged: %q", out.String())
	}
}
