package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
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
	locked := func(loop *SecurityGroupSync) bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		unlock, err := loop.locks.lock(ctx, "vpc")
		if err == nil {
			unlock()
		}
		return err != nil
	}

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
		if len(np.appliedGroups) != 1 || !reflect.DeepEqual(np.appliedGroups[0], store.loadBalancers[0].SecurityGroup()) {
			t.Errorf("wrote %+v", np.appliedGroups)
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

	t.Run("names a vm without groups once", func(t *testing.T) {
		store, np, loop := newLoop()
		store.vmGroups["vm-1"] = nil
		var logged bytes.Buffer
		log.SetOutput(&logged)
		defer log.SetOutput(os.Stderr)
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
	if err != nil || len(got) != 2 || got[0].OVNName != "fjord-sg-1" || got[1].OVNName != "fjord-lb-1" || len(got[1].Rules) != 2 {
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
