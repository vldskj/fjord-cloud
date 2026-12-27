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

// A round that panics ends there. The loop goes on, and not any sooner than it would have.
func TestALoopOutlivesAPanic(t *testing.T) {
	log.SetOutput(&bytes.Buffer{})
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	const every = 100 * time.Millisecond
	for name, run := range map[string]func(ctx context.Context, reads *atomic.Int32){
		"load balancers": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, loop, _, _, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"dns": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store, deps.VPCDNS = brokenStore{f.store, reads}, true
			_, _, loop, _, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"containers": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, loop, _, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"kubernetes": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			k := &fakeKubernetes{}
			deps.Kubernetes = &Kubernetes{Store: brokenKubernetes{k, reads}, ControlPlanes: k, Tenants: k, Workers: fakeWorkers{k}, Links: k, Versions: []string{"v1.37.0"}}
			_, _, _, _, loop, _, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"vm delete": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, _, _, loop, _, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"subnet guard": func(ctx context.Context, reads *atomic.Int32) {
			deps := f.deps
			deps.Store = brokenStore{f.store, reads}
			_, _, _, _, _, _, loop, _ := NewRouterWithSyncs(deps)
			loop.Run(ctx, every)
		},
		"floating ips": func(ctx context.Context, reads *atomic.Int32) {
			loop := &FloatingIPSync{ready: noneReady{}, locks: &vpcLocks{}, list: func(context.Context) ([]domain.FloatingIPNetwork, error) {
				reads.Add(1)
				panic("broken list")
			}}
			loop.Run(ctx, every)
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
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	for _, id := range []string{"one", "two"} {
		f.store.vms = append(f.store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", SubnetID: "a", Status: domain.VirtualMachineDeleting})
	}
	f.deps.Provisioner = brokenFor{f.vms, "one"}
	f.deps.StatusReader = fakeStatusReader{}
	_, _, _, _, _, loop, _, _ := NewRouterWithSyncs(f.deps)
	for range 2 {
		loop.round(t.Context())
	}
	if len(f.store.vms) != 1 || f.store.vms[0].ID != "one" {
		t.Errorf("left: %+v", f.store.vms)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for locks, name := range map[*vpcLocks]string{loop.vmLocks: "vm/one", loop.locks: "platform-app"} {
		unlock, err := locks.lock(ctx, name)
		if err != nil {
			t.Fatalf("%s is still locked", name)
		}
		unlock()
	}
	// It is told as a failure that goes on, with one stack.
	if text := out.String(); strings.Count(text, "vm one: panic: broken VM") != 1 || strings.Count(text, "[running]:") != 1 || strings.Contains(text, "no longer fails") {
		t.Errorf("logged %s", text)
	}
	f.deps.Provisioner.(brokenFor).recordingProvisioner.deletedVMs = nil
	loop.provisioner = f.vms
	if loop.round(t.Context()); len(f.store.vms) != 0 || !strings.Contains(out.String(), "no longer fails") {
		t.Errorf("once it works: %+v", f.store.vms)
	}
}

// What a panicking round did not get to is neither over nor forgotten.
func TestAPanickedRoundEndsNoFailure(t *testing.T) {
	var out bytes.Buffer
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
	log.SetOutput(&bytes.Buffer{})
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	deps := f.deps
	var reads atomic.Int32
	deps.Store = brokenContainers{f.store, &reads}
	_, _, _, loop, _, _, _, _ := NewRouterWithSyncs(deps)
	loop.interval = time.Millisecond
	loop.follow(domain.Container{ID: "one", ProjectID: "platform", NetworkID: "n"})
	for range 200 {
		if reads.Load() > 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reads.Load() <= 2 {
		t.Errorf("tried %d times", reads.Load())
	}
	loop.mu.Lock()
	loop.followed["one"] = time.Time{}
	loop.mu.Unlock()
	for range 200 {
		loop.mu.Lock()
		_, going := loop.followed["one"]
		loop.mu.Unlock()
		if !going {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Error("still followed")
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

// brokenProject panics at the addresses of the VMs of project "broken".
type brokenProject struct{ NetworkStatusReader }

func (r brokenProject) VirtualMachineIPs(ctx context.Context, projectID string) (map[string]string, error) {
	if projectID == "broken" {
		panic("broken project")
	}
	return r.NetworkStatusReader.VirtualMachineIPs(ctx, projectID)
}

// A VM or VPC that panics keeps no other from its DNS server.
func TestOnePanicDoesNotHoldTheOthersDNSUp(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f := newDNSFixture("a")
	f.store.networks = append([]domain.Network{{ID: "broken-app", ProjectID: "broken", Name: "app", CIDR: "10.0.0.0/16", OVNVPCName: "fjord-vpc-broken-app"}}, f.store.networks...)
	f.store.subnets = append(f.store.subnets, domain.Subnet{ID: "b", ProjectID: "broken", NetworkID: "broken-app", Name: "b", Type: "private", CIDR: "10.0.0.0/24", Gateway: "10.0.0.1"})
	for _, id := range []string{"one", "two"} {
		f.store.vms = append(f.store.vms, domain.VirtualMachine{ID: id, ProjectID: "platform", SubnetID: "a"})
	}
	f.deps.Provisioner = brokenVMDNS{f.vms, "one"}
	f.deps.NetworkStatusReader = brokenProject{f.deps.NetworkStatusReader}
	f.restart()
	f.sync.round(t.Context())
	if got := strings.Join(f.vms.dnsCalls, ","); got != "two true" {
		t.Errorf("VMs told of their server: %q", got)
	}
	for _, want := range []string{"broken-app: panic: broken project", "vm one: panic: broken VM"} {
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
	log.SetOutput(&bytes.Buffer{})
	defer log.SetOutput(os.Stderr)
	f := newLBFixture(t, func(d *Dependencies) { d.NetworkStatusReader = brokenProject{d.NetworkStatusReader} }).withWeb()
	f.store.loadBalancers = append([]domain.LoadBalancer{{ID: "lb-broken", ProjectID: "broken", NetworkID: "broken-app"}}, f.store.loadBalancers...)
	_, loop, _, _, _, _, _, _ := NewRouterWithSyncs(f.deps) // which has written nothing yet
	loop.round(t.Context())
	if len(f.provisioner.loadBalancerCalls) == 0 {
		t.Error("the other was not written")
	}
}

// A container that panics as its next step is chosen keeps no other from its own.
func TestOnePanicDoesNotHoldTheOtherContainersUp(t *testing.T) {
	log.SetOutput(&bytes.Buffer{})
	defer log.SetOutput(os.Stderr)
	f := newContainerFixture(t)
	for _, id := range []string{"one", "two"} { // whose pods are lost
		f.store.containers = append(f.store.containers, domain.Container{ID: id, ProjectID: "platform", NetworkID: "platform-app", Launched: true, RestartPolicy: domain.RestartAlways})
	}
	_, _, _, loop, _, _, _, _ := NewRouterWithSyncs(f.deps)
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
	log.SetOutput(&bytes.Buffer{})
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	unlock, err := locks.lock(ctx, f.store.subnets[0].NetworkID)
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
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if unlock, err := locks.lock(ctx, "vpc"); err != nil {
			t.Errorf("%s: the vpc is still locked", name)
		} else {
			unlock()
		}
		cancel()
	}
}
