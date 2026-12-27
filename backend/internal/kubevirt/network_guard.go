package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// The network guard closes the ranges of the subnet guard by kube-ovn security groups of our own on every port, too.
// They depend on the VPC's range and not on its subnets. Its rules count before users' only once those have
// groupRulePriority; SecurityGroupSync logs when all do. A load balancer's pod that the cluster starts again gets its
// group within a minute.
const (
	// networkGuardManager is managedByLabel on these groups. Versions from before them delete the "fjord" groups they
	// do not know.
	networkGuardManager = "fjord-guard"
	networkGuardPrefix  = "fjord-guard-"
	// networkGuardOpenGroup lets everything through, for a port without a group of its user: kube-ovn drops what no
	// rule allows as soon as a port has any group. A VPC's ID has a hyphen, so none is "open".
	networkGuardOpenGroup = networkGuardPrefix + "open"

	// Of a port's rules, those with the lowest number count.
	networkGuardDropPriority = int64(1)
	groupRulePriority        = int64(2)
	networkGuardOpenPriority = int64(3)
)

// VPCRangesLookup lists every VPC.
type VPCRangesLookup func(ctx context.Context) ([]domain.VPCRanges, error)

// UseNetworkGuard puts the guard on every VPC and port. It closes what UseSubnetGuard was given.
func (p *NetworkProvisioner) UseNetworkGuard(lookup VPCRangesLookup) { p.vpcRanges = lookup }

func (p *NetworkProvisioner) networkGuardOn() bool { return p.guard != nil && p.vpcRanges != nil }

// networkGuardDrop is the group that drops what a VPC may not reach. The same VPC always gives the same rules in the
// same order: kube-ovn writes a group again when either changes.
func (p *NetworkProvisioner) networkGuardDrop(vpc domain.VPCRanges) map[string]any {
	drop := func(address, protocol string, ports ...int64) any {
		rule := map[string]any{"ipVersion": "ipv4", "priority": networkGuardDropPriority, "policy": "drop", "protocol": protocol,
			"remoteType": "address", "remoteAddress": address}
		if len(ports) == 2 {
			rule["portRangeMin"], rule["portRangeMax"] = ports[0], ports[1]
		}
		return rule
	}
	egress := []any{}
	for _, cidr := range prefixesWithout(p.guard.blocked, slices.Concat(vpc.CIDRs, p.guard.open)) {
		egress = append(egress, drop(cidr, "all"))
	}
	for _, server := range p.guard.dns {
		address := server + "/32"
		egress = append(egress, drop(address, "tcp", 1, 52), drop(address, "tcp", 54, 65535), drop(address, "udp", 1, 52), drop(address, "udp", 54, 65535), drop(address, "icmp"))
	}
	return networkGuardGroup(networkGuardPrefix+vpc.ID, []any{}, egress)
}

func networkGuardOpen() map[string]any {
	all := func() []any {
		return []any{map[string]any{"ipVersion": "ipv4", "priority": networkGuardOpenPriority, "policy": "allow", "protocol": "all",
			"remoteType": "address", "remoteAddress": "0.0.0.0/0"}}
	}
	return networkGuardGroup(networkGuardOpenGroup, all(), all())
}

func networkGuardGroup(name string, ingress, egress []any) map[string]any {
	group := securityGroupReference(name)
	group["metadata"].(map[string]any)["labels"] = map[string]any{managedByLabel: networkGuardManager}
	group["spec"] = map[string]any{"ingressRules": ingress, "egressRules": egress}
	return group
}

// attachedGroups names the groups on a port: its user's with their twins, and with the guard on also the guard's.
func attachedGroups(subnet domain.Subnet, groups []domain.SecurityGroupRef, guard bool) []string {
	names := domain.GroupsInCluster(groups)
	if guard {
		if len(groups) == 0 {
			names = append(names, networkGuardOpenGroup)
		}
		names = append(names, networkGuardPrefix+subnet.NetworkID)
	}
	return names
}

// groupHandled says whether kube-ovn has made a group.
func groupHandled(group SecurityGroupState) bool {
	status := group.Status
	return group.Spec != nil && status["portGroup"] != nil && status["portGroup"] != "" && status["ingressLastSyncSuccess"] == true && status["egressLastSyncSuccess"] == true &&
		(status["allowSameGroupTraffic"] == true) == (group.Spec["allowSameGroupTraffic"] == true)
}

// networkGuards is every group of the guard.
func (p *NetworkProvisioner) networkGuards(ctx context.Context) ([]map[string]any, error) {
	vpcs, err := p.vpcRanges(ctx)
	if err != nil {
		return nil, fmt.Errorf("list vpcs: %w", err)
	}
	groups := []map[string]any{networkGuardOpen()}
	for _, vpc := range vpcs {
		groups = append(groups, p.networkGuardDrop(vpc))
	}
	return groups, nil
}

// GuardLoadBalancerPods puts the twin of their group and the guard's on the pods of load balancers that do not have them,
// which the cluster started again by itself.
func (p *NetworkProvisioner) GuardLoadBalancerPods(ctx context.Context, lbs []domain.LoadBalancer) error {
	if p == nil || p.applier == nil || len(lbs) == 0 {
		return nil
	}
	pods, err := p.applier.PodAnnotations(ctx, p.namespace, loadBalancerIDLabel)
	if err != nil {
		return fmt.Errorf("list load balancers' pods: %w", err)
	}
	var errs []error
	for _, lb := range lbs {
		wanted, changes := attachedGroups(domain.Subnet{NetworkID: lb.NetworkID}, []domain.SecurityGroupRef{{OVNName: lb.OVNName}}, p.networkGuardOn()), map[string]any{}
		for _, annotations := range pods[lb.ID] {
			for key, value := range annotations {
				if groups := strings.Split(value, ","); strings.HasSuffix(key, ".kubernetes.io/security_groups") && slices.Contains(groups, lb.OVNName) && !sameNames(groups, wanted) {
					changes[key] = strings.Join(wanted, ",")
				}
			}
		}
		if len(changes) == 0 {
			continue
		}
		if err := p.applier.PatchPods(ctx, p.namespace, loadBalancerIDLabel+"="+lb.ID, map[string]any{"metadata": map[string]any{"annotations": changes}}); err != nil {
			errs = append(errs, fmt.Errorf("guard load balancer %s: %w", lb.ID, err))
		}
	}
	return errors.Join(errs...)
}

// SyncNetworkGuards writes the guard's groups that are not in the cluster as they should be, and deletes those of VPCs
// that are gone. The cluster is read first, so that the group of a VPC made meanwhile is not taken for a leftover.
func (p *NetworkProvisioner) SyncNetworkGuards(ctx context.Context) error {
	if p == nil || p.applier == nil || !p.networkGuardOn() {
		return nil
	}
	existing, err := p.applier.SecurityGroups(ctx)
	if err != nil {
		return fmt.Errorf("list security groups: %w", err)
	}
	groups, err := p.networkGuards(ctx)
	if err != nil {
		return err
	}
	var errs []error
	known := map[string]bool{}
	for _, group := range groups {
		name := group["metadata"].(map[string]any)["name"].(string)
		known[name] = true
		if sameGroup(existing[name], group) {
			continue
		}
		if err := p.applier.Apply(ctx, group); err != nil {
			errs = append(errs, fmt.Errorf("apply %s: %w", name, err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(existing)) {
		if !strings.HasPrefix(name, networkGuardPrefix) || known[name] {
			continue
		}
		if err := p.applier.Delete(ctx, securityGroupReference(name)); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// prefixesWithout covers the addresses of blocked that are not in open, in order and with as few prefixes as it takes.
// What cannot be read as a range or address is left out.
func prefixesWithout(blocked, open []string) []string {
	parse := func(values []string) []netip.Prefix {
		var out []netip.Prefix
		for _, value := range values {
			prefix, err := netip.ParsePrefix(value)
			if addr, addrErr := netip.ParseAddr(value); addrErr == nil {
				prefix, err = netip.PrefixFrom(addr, addr.BitLen()), nil
			}
			if err == nil && prefix.Addr().Is4() {
				out = append(out, prefix.Masked())
			}
		}
		slices.SortFunc(out, func(a, b netip.Prefix) int {
			if c := a.Addr().Compare(b.Addr()); c != 0 {
				return c
			}
			return a.Bits() - b.Bits()
		})
		return out
	}
	holes := parse(open)
	var out []string
	var cover func(prefix netip.Prefix)
	cover = func(prefix netip.Prefix) {
		overlaps := func(hole netip.Prefix) bool { return hole.Overlaps(prefix) }
		if i := slices.IndexFunc(holes, overlaps); i < 0 {
			out = append(out, prefix.String())
			return
		}
		if slices.ContainsFunc(holes, func(hole netip.Prefix) bool { return overlaps(hole) && hole.Bits() <= prefix.Bits() }) {
			return
		}
		half := netip.PrefixFrom(prefix.Addr(), prefix.Bits()+1)
		upper := prefix.Addr().As4()
		upper[prefix.Bits()/8] |= 1 << (7 - prefix.Bits()%8)
		cover(half)
		cover(netip.PrefixFrom(netip.AddrFrom4(upper), half.Bits()))
	}
	var last netip.Prefix
	for _, prefix := range parse(blocked) {
		if last.IsValid() && last.Overlaps(prefix) { // sorted: it is inside the last one
			continue
		}
		last = prefix
		cover(prefix)
	}
	return out
}
