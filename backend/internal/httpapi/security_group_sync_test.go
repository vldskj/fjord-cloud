package httpapi

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

func (s *fakeCatalogStore) ListAllSecurityGroups(context.Context) ([]domain.SecurityGroupDetail, error) {
	return append([]domain.SecurityGroupDetail{}, s.groups...), s.listGroupsErr
}

func (s *fakeCatalogStore) ListAllVMSecurityGroups(context.Context) ([]domain.VMSecurityGroups, error) {
	var out []domain.VMSecurityGroups
	for _, vm := range s.vms {
		for _, subnet := range s.subnets {
			if subnet.ID == vm.SubnetID {
				out = append(out, domain.VMSecurityGroups{VM: vm, Subnet: subnet, Groups: s.vmGroups[vm.ID]})
			}
		}
	}
	return out, nil
}

func (p *recordingNetworkProvisioner) SecurityGroupDrift(_ context.Context, groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
	if p.onDrift == nil {
		return domain.SecurityGroupDrift{}, nil
	}
	return p.onDrift(groups, vms)
}

func (p *recordingNetworkProvisioner) ReplaceSecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) (func(context.Context) (bool, error), error) {
	return p.handled, p.ApplySecurityGroup(ctx, group)
}

func (p *recordingNetworkProvisioner) GuardLoadBalancerPods(_ context.Context, lbs []domain.LoadBalancer) error {
	p.guardedLBs = lbs
	return nil
}

func TestVPCsInReservedRanges(t *testing.T) {
	vpcs := []domain.VPCRanges{{ID: "a", CIDRs: []string{"10.1.0.0/16"}}, {ID: "b", CIDRs: []string{"10.1.0.0/16", "192.168.0.0/16"}}}
	got := VPCsInReservedRanges(vpcs, []netip.Prefix{netip.MustParsePrefix("192.168.140.0/24")})
	if want := []string{"b (192.168.0.0/16 overlaps 192.168.140.0/24)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestSecurityGroupSync(t *testing.T) {
	web := domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: "sg-web", ProjectID: "platform", NetworkID: "vpc", OVNName: "fjord-sg-web"}}
	db := domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: "sg-db", ProjectID: "platform", NetworkID: "vpc", OVNName: "fjord-sg-db"}}
	newLoop := func() (*fakeCatalogStore, *recordingNetworkProvisioner, *SecurityGroupSync) {
		store := &fakeCatalogStore{
			groups:   []domain.SecurityGroupDetail{web, db},
			subnets:  []domain.Subnet{{ID: "a", ProjectID: "platform", NetworkID: "vpc"}},
			vms:      []domain.VirtualMachine{{ID: "vm-1", ProjectID: "platform", SubnetID: "a"}, {ID: "vm-2", ProjectID: "platform", SubnetID: "a"}},
			vmGroups: map[string][]domain.SecurityGroupRef{"vm-1": {{OVNName: "fjord-sg-web"}}, "vm-2": {{OVNName: "fjord-sg-db"}}},
		}
		np := &recordingNetworkProvisioner{}
		_, _, _, _, _, _, _, _, loop := NewRouterWithSyncs(Dependencies{Version: "test", Store: store, NetworkProvisioner: np})
		return store, np, loop
	}
	locked := func(loop *SecurityGroupSync) bool { return loop.locks.holds(vpcLock("vpc")) }

	t.Run("writes only what differs, once", func(t *testing.T) {
		_, np, loop := newLoop()
		drift := domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-db": true}, VMs: map[string]bool{"vm-1": true}}
		np.onDrift = func(groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			if one := len(groups)+len(vms) == 1; one != locked(loop) {
				t.Errorf("%d groups and %d vms compared, locked: %v", len(groups), len(vms), !one)
			}
			return drift, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 1 || np.appliedGroups[0].ID != "sg-db" || !reflect.DeepEqual(np.vmGroups, [][]string{{"fjord-sg-web"}}) {
			t.Fatalf("wrote groups %v, vms %v", np.appliedGroups, np.vmGroups)
		}
		drift = domain.SecurityGroupDrift{}
		loop.round(context.Background())
		if len(np.appliedGroups) != 1 || len(np.vmGroups) != 1 {
			t.Errorf("wrote again: groups %v, vms %v", np.appliedGroups, np.vmGroups)
		}
	})

	t.Run("leaves a change that was under way", func(t *testing.T) {
		_, np, loop := newLoop()
		np.onDrift = func(groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			if len(groups)+len(vms) == 1 { // done by the time the lock is free
				return domain.SecurityGroupDrift{}, nil
			}
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true}, VMs: map[string]bool{"vm-1": true, "vm-2": true}}, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 0 || len(np.vmGroups) != 0 {
			t.Errorf("wrote groups %v, vms %v", np.appliedGroups, np.vmGroups)
		}
	})

	t.Run("writes what the database has under the lock", func(t *testing.T) {
		store, np, loop := newLoop()
		np.onDrift = func(groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			if len(vms) == 2 { // a request changes them right after
				store.vmGroups["vm-1"] = []domain.SecurityGroupRef{{OVNName: "fjord-sg-db"}}
			}
			return domain.SecurityGroupDrift{VMs: map[string]bool{"vm-1": true}}, nil
		}
		loop.round(context.Background())
		if !reflect.DeepEqual(np.vmGroups, [][]string{{"fjord-sg-db"}}) {
			t.Errorf("wrote %v", np.vmGroups)
		}
	})

	t.Run("leaves a vm made again in another vpc", func(t *testing.T) {
		store, np, loop := newLoop()
		np.onDrift = func(groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			if len(vms) == 2 { // right after, one of the same name is in a VPC whose lock is not held
				store.subnets = append(store.subnets, domain.Subnet{ID: "b", ProjectID: "platform", NetworkID: "other"})
				store.vms[0].SubnetID = "b"
			}
			return domain.SecurityGroupDrift{VMs: map[string]bool{"vm-1": true}}, nil
		}
		loop.round(context.Background())
		if len(np.vmGroups) != 0 {
			t.Errorf("wrote %v without the lock of its vpc", np.vmGroups)
		}
	})

	t.Run("writes load balancers' groups, but not of one being deleted", func(t *testing.T) {
		store, np, loop := newLoop()
		store.loadBalancers = []domain.LoadBalancer{
			{ID: "lb-1", ProjectID: "platform", NetworkID: "vpc", OVNName: "fjord-lb-1", Status: "Running"},
			{ID: "lb-2", ProjectID: "platform", NetworkID: "vpc", OVNName: "fjord-lb-2", Status: domain.LoadBalancerDeleting},
		}
		np.onDrift = func(groups []domain.SecurityGroupDetail, _ []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			drift := domain.SecurityGroupDrift{Groups: map[string]bool{}}
			for _, g := range groups {
				drift.Groups[g.OVNName] = g.OfLoadBalancer
			}
			return drift, nil
		}
		drift, err := loop.Drift(context.Background())
		if err != nil || !drift.Groups["fjord-lb-1"] || drift.Groups["fjord-lb-2"] || len(np.appliedGroups) != 0 {
			t.Errorf("drift %v %v, wrote %v", drift, err, np.appliedGroups)
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 2 || !reflect.DeepEqual(np.appliedGroups[0], np.appliedGroups[1].Twin()) || !reflect.DeepEqual(np.appliedGroups[1], store.loadBalancers[0].SecurityGroup()) {
			t.Errorf("wrote %+v", np.appliedGroups)
		}
	})

	t.Run("writes twins, then ports, then the groups themselves", func(t *testing.T) {
		_, np, loop := newLoop()
		loop.pause, loop.wait = time.Millisecond, time.Millisecond
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-web-b": true}, VMs: map[string]bool{"vm-1": true}}, nil
		}
		vmsThen := -1
		np.handled = func(context.Context) (bool, error) { vmsThen = len(np.vmGroups); return true, nil }
		loop.round(context.Background())
		if len(np.appliedGroups) != 2 || np.appliedGroups[0].OVNName != "fjord-sg-web-b" || np.appliedGroups[1].OVNName != "fjord-sg-web" || vmsThen != 1 {
			t.Errorf("wrote %+v, the second after %d vms", np.appliedGroups, vmsThen)
		}
	})

	t.Run("leaves a group alone while its twin is not whole, for a round", func(t *testing.T) {
		_, np, loop := newLoop()
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true}, Pending: []string{"fjord-sg-web-b"}}, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 0 {
			t.Errorf("wrote %+v", np.appliedGroups)
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 1 {
			t.Errorf("a removed rule stays open: wrote %+v", np.appliedGroups)
		}

		_, np, loop = newLoop()
		np.groupErr = errors.New("down") // the twin's write
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-web-b": true}}, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 1 || np.appliedGroups[0].OVNName != "fjord-sg-web-b" {
			t.Errorf("wrote %+v", np.appliedGroups)
		}

		_, np, loop = newLoop()
		np.restoreErr = errors.New("refused") // every write
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-web-b": true}}, nil
		}
		loop.round(context.Background())
		loop.round(context.Background())
		if last := np.appliedGroups[len(np.appliedGroups)-1]; len(np.appliedGroups) != 3 || last.OVNName != "fjord-sg-web" {
			t.Errorf("a twin that is never written keeps a removed rule open: wrote %+v", np.appliedGroups)
		}
	})

	t.Run("a failure does not stop the others", func(t *testing.T) {
		_, np, loop := newLoop()
		np.groupErr = errors.New("down") // fails the first write of each kind
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-db": true}, VMs: map[string]bool{"vm-1": true, "vm-2": true}}, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 2 || len(np.vmGroups) != 2 || len(loop.failures.logged) != 2 {
			t.Errorf("groups %v, vms %v, failures %v", np.appliedGroups, np.vmGroups, loop.failures.logged)
		}
	})

	t.Run("writes the network guards every round", func(t *testing.T) {
		np := &recordingNetworkProvisioner{}
		_, _, _, _, _, _, guards, _, _ := NewRouterWithSyncs(Dependencies{Version: "test", Store: &fakeCatalogStore{}, NetworkProvisioner: np})
		guards.round(context.Background())
		if np.guardSyncs != 1 {
			t.Errorf("%d times", np.guardSyncs)
		}
	})

	t.Run("goes from one changed group to the next when kube-ovn has handled it", func(t *testing.T) {
		_, np, loop := newLoop()
		loop.pause, loop.wait = time.Millisecond, 20*time.Millisecond
		left := map[string]bool{"fjord-sg-web": true, "fjord-sg-db": true}
		np.onDrift = func(groups []domain.SecurityGroupDetail, _ []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			for _, g := range np.appliedGroups {
				delete(left, g.OVNName)
			}
			return domain.SecurityGroupDrift{Groups: left}, nil
		}
		logged := collectLog(t)
		const all = "all 2 security groups are in the cluster"

		done := false
		np.handled = func(context.Context) (bool, error) {
			if locked(loop) {
				t.Error("holds the vpc while it waits")
			}
			return done, nil
		}
		loop.round(context.Background())
		if len(np.appliedGroups) != 1 || len(loop.failures.logged) != 1 || strings.Contains(logged.String(), all) {
			t.Errorf("went on after %d groups, failures %v\n%s", len(np.appliedGroups), loop.failures.logged, logged.String())
		}
		loop.round(context.Background()) // the first one is still not handled
		if len(np.appliedGroups) != 1 || strings.Contains(logged.String(), all) {
			t.Errorf("wrote %d groups\n%s", len(np.appliedGroups), logged.String())
		}
		done = true
		loop.round(context.Background())
		loop.round(context.Background())
		loop.round(context.Background())
		if n := strings.Count(logged.String(), all); len(np.appliedGroups) != 2 || len(loop.failures.logged) != 0 || n != 1 {
			t.Errorf("wrote %d groups, failures %v, said %d times that all are there\n%s", len(np.appliedGroups), loop.failures.logged, n, logged.String())
		}
	})

	t.Run("does not wait for one group forever", func(t *testing.T) {
		_, np, loop := newLoop()
		loop.pause, loop.wait = time.Millisecond, time.Millisecond
		np.handled = func(context.Context) (bool, error) { return false, nil }
		np.onDrift = func(groups []domain.SecurityGroupDetail, _ []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			drift := domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-db": true}}
			for _, g := range np.appliedGroups {
				delete(drift.Groups, g.OVNName)
			}
			return drift, nil
		}
		for range syncUnhandledRounds + 2 {
			loop.round(context.Background())
		}
		if len(np.appliedGroups) != 2 {
			t.Errorf("wrote %d groups", len(np.appliedGroups))
		}
	})

	t.Run("does not say that all are there while the network is behind", func(t *testing.T) {
		_, np, loop := newLoop()
		logged := collectLog(t)
		pending := []string{"fjord-guard-open", "the port of w-1"}
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Pending: pending}, nil
		}
		loop.round(context.Background())
		if logged.String() != "" {
			t.Errorf("at once: %s", logged.String())
		}
		loop.round(context.Background())
		if !strings.Contains(logged.String(), "fjord-guard-open, the port of w-1") || strings.Contains(logged.String(), "all 2 security groups") {
			t.Errorf("still behind: %s", logged.String())
		}
		logged.Reset()
		pending = []string{"fjord-sg-new", "the port of w-1"}
		loop.round(context.Background())
		loop.failures.logged = map[string]time.Time{} // as if an hour had passed
		pending = []string{"fjord-sg-newer", "the port of w-1"}
		loop.round(context.Background())
		if strings.Contains(logged.String(), "new") {
			t.Errorf("names what was just made: %s", logged.String())
		}
		pending = nil
		loop.round(context.Background())
		if !strings.Contains(logged.String(), "all 2 security groups") {
			t.Errorf("done: %s", logged.String())
		}
	})

	t.Run("keeps a failure under the name of its own group", func(t *testing.T) {
		_, np, loop := newLoop()
		loop.pause, loop.wait = time.Millisecond, time.Millisecond
		asked, behind := 0, []string{"fjord-sg-web"}
		np.handled = func(context.Context) (bool, error) { asked++; return false, nil }
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			drift := domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-db": true}}
			for _, g := range np.appliedGroups {
				delete(drift.Groups, g.OVNName)
			}
			drift.Pending = behind
			return drift, nil
		}
		loop.round(context.Background())
		for loop.unhandled.rounds < syncUnhandledRounds {
			loop.round(context.Background())
		}
		np.handled, asked = nil, 0 // the next group is a new one
		loop.round(context.Background())
		_, web := loop.failures.logged["security group sg-web"]
		if _, db := loop.failures.logged["security group sg-db"]; !web || db || len(np.appliedGroups) != 2 {
			t.Errorf("failures %v, wrote %d groups", loop.failures.logged, len(np.appliedGroups))
		}
		asked = 0
		loop.round(context.Background())
		if _, web := loop.failures.logged["security group sg-web"]; asked != 0 || !web {
			t.Errorf("waited %d times for the group it gave up, failures %v", asked, loop.failures.logged)
		}
		behind = nil
		loop.round(context.Background())
		if len(loop.failures.logged) != 0 || len(loop.givenUp) != 0 {
			t.Errorf("done, but failures %v", loop.failures.logged)
		}
	})

	t.Run("waits for nothing in read-only mode", func(t *testing.T) {
		_, np, loop := newLoop()
		readonly.Enable("security group sync")
		defer readonly.Disable()
		logged := collectLog(t)
		np.handled = func(context.Context) (bool, error) {
			t.Error("waits")
			return true, nil
		}
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{Groups: map[string]bool{"fjord-sg-web": true, "fjord-sg-db": true}, Pending: []string{"fjord-guard-open"}}, nil
		}
		loop.round(context.Background())
		loop.round(context.Background())
		readonly.Summarize()
		loop.round(context.Background())
		if len(np.appliedGroups) != 6 || !strings.Contains(logged.String(), "the list is complete") {
			t.Errorf("looked at %d groups in three rounds\n%s", len(np.appliedGroups), logged.String())
		}
		if n := strings.Count(logged.String(), "the network has not taken over fjord-guard-open"); n != 1 {
			t.Errorf("says %d times what the network is behind with\n%s", n, logged.String())
		}
	})

	t.Run("does not call what it only looked at done in read-only mode", func(t *testing.T) {
		_, np, loop := newLoop()
		readonly.Enable("security group sync")
		defer readonly.Disable()
		logged := collectLog(t)
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			return domain.SecurityGroupDrift{}, nil // as the second round reads what the first would have changed
		}
		loop.round(context.Background())
		if strings.Contains(logged.String(), "as they should be") {
			t.Errorf("logged %s", logged.String())
		}
	})

	t.Run("guards the pods of load balancers", func(t *testing.T) {
		store, np, loop := newLoop()
		store.loadBalancers = []domain.LoadBalancer{{ID: "lb-1", NetworkID: "vpc", Status: "Running"}, {ID: "lb-2", NetworkID: "vpc", Status: domain.LoadBalancerDeleting}}
		loop.round(context.Background())
		if len(np.guardedLBs) != 1 || np.guardedLBs[0].ID != "lb-1" {
			t.Errorf("guarded %v", np.guardedLBs)
		}
	})

	t.Run("names a vm without groups once", func(t *testing.T) {
		store, np, loop := newLoop()
		store.vmGroups["vm-1"] = nil
		logged := collectLog(t)
		loop.round(context.Background())
		loop.round(context.Background())
		if n := strings.Count(logged.String(), "vm-1"); n != 1 || strings.Contains(logged.String(), "vm-2") || len(np.vmGroups) != 0 {
			t.Errorf("named %d times, wrote %v:\n%s", n, np.vmGroups, logged.String())
		}
	})

	t.Run("writes nothing without the database", func(t *testing.T) {
		store, np, loop := newLoop()
		store.listGroupsErr = errors.New("down")
		np.onDrift = func([]domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
			t.Error("compared")
			return domain.SecurityGroupDrift{}, nil
		}
		loop.round(context.Background())
	})
}

// The startup sync deletes every group it is not given: a load balancer's would leave its ports open, and a
// list that could not be read must not pass for an empty one.
func TestSyncedSecurityGroupsHoldLoadBalancers(t *testing.T) {
	groups := func(err error) func(context.Context) ([]domain.SecurityGroupDetail, error) {
		return func(context.Context) ([]domain.SecurityGroupDetail, error) {
			return []domain.SecurityGroupDetail{{SecurityGroup: domain.SecurityGroup{OVNName: "fjord-sg-1"}}}, err
		}
	}
	lbs := func(err error) func(context.Context) ([]domain.LoadBalancer, error) {
		return func(context.Context) ([]domain.LoadBalancer, error) {
			return []domain.LoadBalancer{{OVNName: "fjord-lb-1", Listeners: []domain.LoadBalancerListener{{Port: 80, AllowedCIDRs: []string{"0.0.0.0/0"}}}}}, err
		}
	}
	got, err := SecurityGroupsToSync(groups(nil), lbs(nil))(context.Background())
	names := []string{}
	for _, g := range got {
		names = append(names, g.OVNName)
	}
	if want := []string{"fjord-sg-1-b", "fjord-lb-1-b", "fjord-sg-1", "fjord-lb-1"}; err != nil || !reflect.DeepEqual(names, want) || len(got[1].Rules) != 2 || len(got[3].Rules) != 2 {
		t.Errorf("groups %+v, %v", got, err)
	}
	down := errors.New("database down")
	if _, err := SecurityGroupsToSync(groups(down), lbs(nil))(context.Background()); !errors.Is(err, down) {
		t.Errorf("unreadable security groups: %v", err)
	}
	if _, err := SecurityGroupsToSync(groups(nil), lbs(down))(context.Background()); !errors.Is(err, down) {
		t.Errorf("unreadable load balancers: %v", err)
	}
}
