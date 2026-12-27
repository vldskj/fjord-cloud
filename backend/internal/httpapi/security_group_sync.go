package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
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
	// Ports lose a group's rules for a moment when it is written again, so the next one follows only when the network
	// is done with it, for which wait is the longest, and after a pause.
	wait, pause time.Duration
	unhandled   *unhandledGroup
	givenUp     map[string]string // the IDs of groups that are no longer waited for, by OVN name, until the network has them
	pending     []string          // what the network was behind with in the last round
	late        []string          // what of it was logged in read-only mode
	failed      map[string]bool   // the OVN names of the groups that could not be written in the last round
	complete    bool              // the last round found nothing left to do
}

// unhandledGroup is the last group written, while the network is not done with it.
type unhandledGroup struct {
	id      string
	ovnName string
	handled func(context.Context) (bool, error)
	rounds  int
}

var errNotTakenOver = errors.New("the network has not taken it over yet")

// syncUnhandledRounds is how many rounds the other groups wait for one that the network does not get done with: it may
// need one of them.
const syncUnhandledRounds = 3

// SecurityGroupsToSync lists the users' groups and the load balancers' own, the twins of all of them first. The sync at start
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
		out := make([]domain.SecurityGroupDetail, 0, 2*len(all))
		for _, g := range all {
			out = append(out, g.Twin())
		}
		return append(out, all...), nil
	}
}

// Run syncs once and then at every interval until ctx ends.
func (s *SecurityGroupSync) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.failures.round(func() { s.round(ctx) })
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
	s.failures.log(s.look(ctx)) // not after a panic, which leaves unsaid what still fails
}

// look writes what differs and returns what failed, by what it is about.
func (s *SecurityGroupSync) look(ctx context.Context) map[string]error {
	failures := map[string]error{}
	groups, vms, drift, err := s.compare(ctx, "", "")
	if err != nil {
		failures["compare with the cluster"] = err
		return failures
	}
	bare := map[string]bool{}
	for _, vm := range vms {
		if len(vm.Groups) == 0 && !vm.Worker {
			bare[vm.VM.ID] = true
			if !s.bare[vm.VM.ID] {
				log.Printf("security group sync: vm %s has no security group", vm.VM.ID)
			}
		}
	}
	s.bare = bare
	// Groups first: a VM's port is open to all while it has only groups the cluster does not have.
	// The first half of groups is the twins of the second.
	twins, originals := groups[:len(groups)/2], groups[len(groups)/2:]
	differ := 0
	for _, group := range originals {
		if drift.Groups[group.OVNName] || drift.Groups[domain.TwinGroup(group.OVNName)] {
			differ++
		}
	}
	if differ > 0 {
		log.Printf("security group sync: %d of %d security groups differ", differ, len(originals))
	}
	await := func() {
		if s.unhandled == nil {
			return
		}
		id := s.unhandled.id
		if err := s.awaitUnhandled(ctx); err != nil {
			failures["security group "+id] = err
			if s.unhandled.rounds > syncUnhandledRounds {
				if s.givenUp == nil {
					s.givenUp = map[string]string{}
				}
				s.givenUp[s.unhandled.ovnName] = s.unhandled.id
				s.unhandled = nil
			}
		}
	}
	for name, id := range s.givenUp {
		if drift.Groups[name] || slices.Contains(drift.Pending, name) {
			failures["security group "+id] = errNotTakenOver
		} else {
			delete(s.givenUp, name)
		}
	}
	await()
	failed := map[string]bool{}
	write := func(groups []domain.SecurityGroupDetail) {
		for _, group := range groups {
			if s.unhandled != nil {
				break
			}
			// While its twin is not whole, or could not be written, a group is all its ports have. After a round of that it
			// is written anyway: a rule that was removed is open until then.
			twin := domain.TwinGroup(group.OVNName)
			if failed[twin] && !s.failed[twin] || slices.Contains(drift.Pending, twin) && !slices.Contains(s.pending, twin) {
				continue
			}
			if drift.Groups[group.OVNName] {
				if err := s.sync(ctx, group.NetworkID, group.OVNName, ""); err != nil {
					failures["security group "+group.ID] = err
					failed[group.OVNName] = true
					continue
				}
				await()
			}
		}
	}
	// The ports get the twins before the groups themselves are written.
	write(twins)
	for _, vm := range vms {
		if drift.VMs[vm.VM.ID] {
			if err := s.sync(ctx, vm.Subnet.NetworkID, "", vm.VM.ID); err != nil {
				failures["security groups of vm "+vm.VM.ID] = err
			}
		}
	}
	if err := s.guardLoadBalancers(ctx); err != nil {
		failures["load balancers' pods"] = err
	}
	write(originals)
	s.failed = failed
	// A group that was just made is behind for a moment.
	var late []string
	for _, what := range drift.Pending {
		if slices.Contains(s.pending, what) {
			late = append(late, what)
		}
	}
	if readonly.On() {
		// No failure: the list of what would be done is complete without it.
		if len(late) > 0 && !slices.Equal(late, s.late) {
			log.Printf("security group sync: the network has not taken over %s", strings.Join(late, ", "))
		}
		s.late = late
	} else if len(late) > 0 {
		failures["what the network has not taken over"] = errors.New(strings.Join(late, ", "))
	}
	s.pending = drift.Pending
	complete := len(drift.Pending) == 0 && differ == 0 && len(drift.VMs) == 0 && s.unhandled == nil && len(failures) == 0
	// Said of the rules in OVN and of what the VMs ask for. Whether their ports have joined the groups, and what
	// containers have, is not looked at. In read-only mode what was read has the changes that were not made.
	if complete && !s.complete && !readonly.On() {
		log.Printf("security group sync: all %d security groups are in the cluster as they should be, and set on all VMs", len(originals))
	}
	s.complete = complete
	return failures
}

// awaitUnhandled waits until the network is done with the group written last, and then pauses.
func (s *SecurityGroupSync) awaitUnhandled(ctx context.Context) (err error) {
	defer crash.Into(&err, "security group "+s.unhandled.id)
	ctx, cancel := context.WithTimeout(ctx, s.wait+s.pause)
	defer cancel()
	sleep := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	s.unhandled.rounds++
	for until := time.Now().Add(s.wait); ; sleep(min(s.pause, 200*time.Millisecond)) {
		done, err := s.unhandled.handled(ctx)
		if done {
			s.unhandled = nil
			sleep(s.pause)
			return nil
		}
		if err != nil {
			return err
		}
		if !time.Now().Before(until) {
			return errNotTakenOver
		}
	}
}

func (s *SecurityGroupSync) guardLoadBalancers(ctx context.Context) (err error) {
	defer crash.Into(&err, "guard the load balancers' pods")
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	lbs, err := s.store.ListAllLoadBalancers(ctx)
	if err != nil {
		return err
	}
	lbs = slices.DeleteFunc(lbs, func(lb domain.LoadBalancer) bool { return lb.Status == domain.LoadBalancerDeleting })
	return s.provisioner.GuardLoadBalancerPods(ctx, lbs)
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
func (s *SecurityGroupSync) sync(ctx context.Context, networkID, group, vm string) (err error) {
	defer crash.Into(&err, "security group sync "+group+vm)
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.locks.lock(waitCtx, vpcLock(networkID))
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
			handled, err := s.provisioner.ReplaceSecurityGroup(ctx, g)
			if err == nil && handled != nil && !readonly.On() { // nothing was written, so nothing would come
				s.unhandled = &unhandledGroup{id: g.ID, ovnName: g.OVNName, handled: handled}
			}
			return err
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
