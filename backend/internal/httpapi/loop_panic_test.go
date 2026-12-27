package httpapi

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
