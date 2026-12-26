package httpapi

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// SecurityGroupSync has the cluster follow the database in what security groups allow and which VMs have them, after a
// change that failed halfway. It writes only what differs. ContainerSync does so for containers, and
// LoadBalancerSync takes away the group of a load balancer that is being deleted.
type SecurityGroupSync struct {
	store       Store
	provisioner NetworkProvisioner
	locks       *vpcLocks
	failures    failureLog
	bare        map[string]bool // the VMs without groups that were logged
}

// SecurityGroupsToSync lists the users' groups and the load balancers' own. The sync at start
// deletes every group it is not given, so an error in either list is one for both.
func SecurityGroupsToSync(
	groups func(context.Context) ([]domain.SecurityGroupDetail, error),
	loadBalancers func(context.Context) ([]domain.LoadBalancer, error),
) func(context.Context) ([]domain.SecurityGroupDetail, error) {
	return func(ctx context.Context) ([]domain.SecurityGroupDetail, error) {
		all, err := groups(ctx)
		if err != nil {
			return nil, err
		}
		lbs, err := loadBalancers(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range lbs {
			all = append(all, lb.SecurityGroup())
		}
		return all, nil
	}
}

// Run syncs once and then at every interval until ctx ends.
func (s *SecurityGroupSync) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Drift says what differs now, and writes nothing.
func (s *SecurityGroupSync) Drift(ctx context.Context) (domain.SecurityGroupDrift, error) {
	_, _, drift, err := s.compare(ctx, "", "")
	return drift, err
}

func (s *SecurityGroupSync) round(ctx context.Context) {
	failures := map[string]error{}
	defer func() { s.failures.log(failures) }()
	groups, vms, drift, err := s.compare(ctx, "", "")
	if err != nil {
		failures["compare with the cluster"] = err
		return
	}
	bare := map[string]bool{}
	for _, vm := range vms {
		if len(vm.Groups) == 0 {
			bare[vm.VM.ID] = true
			if !s.bare[vm.VM.ID] {
				log.Printf("security group sync: vm %s has no security group and is left as it is", vm.VM.ID)
			}
		}
	}
	s.bare = bare
	// Groups first: a VM's port is open to all while it has only groups the cluster does not have.
	for _, group := range groups {
		if drift.Groups[group.OVNName] {
			if err := s.sync(ctx, group.NetworkID, group.OVNName, ""); err != nil {
				failures["security group "+group.ID] = err
			}
		}
	}
	for _, vm := range vms {
		if drift.VMs[vm.VM.ID] {
			if err := s.sync(ctx, vm.Subnet.NetworkID, "", vm.VM.ID); err != nil {
				failures["security groups of vm "+vm.VM.ID] = err
			}
		}
	}
}

// compare reads the database and then the cluster: everything, or one group by its OVN name or one VM by its ID.
func (s *SecurityGroupSync) compare(ctx context.Context, group, vm string) ([]domain.SecurityGroupDetail, []domain.VMSecurityGroups, domain.SecurityGroupDrift, error) {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	var groups []domain.SecurityGroupDetail
	var vms []domain.VMSecurityGroups
	if vm == "" {
		all, err := SecurityGroupsToSync(s.store.ListAllSecurityGroups, s.store.ListAllLoadBalancers)(ctx)
		if err != nil {
			return nil, nil, domain.SecurityGroupDrift{}, fmt.Errorf("list security groups: %w", err)
		}
		for _, g := range all {
			// The group of a load balancer being deleted has no rules, and may be gone before its record.
			deleting := g.OfLoadBalancer && len(g.Rules) == 0
			if !deleting && (group == "" || g.OVNName == group) {
				groups = append(groups, g)
			}
		}
	}
	if group == "" {
		all, err := s.store.ListAllVMSecurityGroups(ctx)
		if err != nil {
			return nil, nil, domain.SecurityGroupDrift{}, fmt.Errorf("list the groups of virtual machines: %w", err)
		}
		for _, v := range all {
			if vm == "" || v.VM.ID == vm {
				vms = append(vms, v)
			}
		}
	}
	drift, err := s.provisioner.SecurityGroupDrift(ctx, groups, vms)
	return groups, vms, drift, err
}

// sync writes a group or a VM's groups if they still differ under the lock of their VPC: a request may have been
// changing them when they were compared.
func (s *SecurityGroupSync) sync(ctx context.Context, networkID, group, vm string) error {
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.locks.lock(waitCtx, networkID)
	if err != nil {
		return fmt.Errorf("wait for the vpc: %w", err)
	}
	defer unlock()
	groups, vms, drift, err := s.compare(ctx, group, vm)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	for _, g := range groups {
		if drift.Groups[g.OVNName] {
			log.Printf("security group sync: write group %s again", g.ID)
			return s.provisioner.ApplySecurityGroup(ctx, g)
		}
	}
	for _, v := range vms {
		// Made again in another VPC since, whose lock is not held: the next round's.
		if drift.VMs[v.VM.ID] && v.Subnet.NetworkID == networkID {
			log.Printf("security group sync: write the groups of vm %s again", v.VM.ID)
			return s.provisioner.SetVirtualMachineSecurityGroups(ctx, v.VM, v.Subnet, v.Groups)
		}
	}
	return nil
}
