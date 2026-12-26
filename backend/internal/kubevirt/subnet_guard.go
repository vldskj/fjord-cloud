package kubevirt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Every subnet refuses new connections from its VMs and containers to the ranges of the cluster and the networks
// around it, whichever gateway they would leave by. kube-ovn puts a subnet's ACLs in the same OVN tier as security
// groups, whose rules go up to priority 18484, so no group can open what this one closes. For the same reason what
// stays open is left out of the match and not allowed by a rule of its own, which would open it past the groups.
const subnetGuardPriority = 30000

// SubnetInsideLookup lists the subnets of a VPC, by its cluster name, or of all of them for "".
type SubnetInsideLookup func(ctx context.Context, ovnVPCName string) ([]domain.SubnetInside, error)

type subnetGuard struct {
	blocked []string
	open    []string // what is open in the blocked ranges: floating IPs, and the DNS servers, of which only DNS is
	dns     []string // the DNS servers in the blocked ranges
	lookup  SubnetInsideLookup
}

// UseSubnetGuard closes blocked to every subnet, except the VPC itself, DNS to dnsServers and the floating IPs.
func (p *NetworkProvisioner) UseSubnetGuard(blocked, dnsServers []string, floatingIPs []domain.IPRange, lookup SubnetInsideLookup) {
	g := &subnetGuard{blocked: slices.Clone(blocked), lookup: lookup}
	for _, r := range floatingIPs {
		g.open = append(g.open, rangePrefixes(r)...)
	}
	for _, server := range dnsServers {
		addr, err := netip.ParseAddr(server)
		if err == nil && slices.ContainsFunc(blocked, func(cidr string) bool {
			prefix, err := netip.ParsePrefix(cidr)
			return err == nil && prefix.Contains(addr)
		}) {
			g.dns = append(g.dns, server)
		}
	}
	g.open = append(g.open, g.dns...)
	p.guard = g
}

// acls are the rules of a subnet whose VPC is made of the ranges inside.
func (g *subnetGuard) acls(inside []string) []any {
	rule := func(priority int64, action, match string) any {
		return map[string]any{"direction": "from-lport", "priority": priority, "action": action, "match": match}
	}
	set := func(values []string) string { return "{" + strings.Join(values, ", ") + "}" }
	rules := []any{
		// This lets through what is let through anyway. It makes OVN track connections, also in a subnet without
		// security groups, so that answers to a client in a blocked range are no new connections.
		rule(1, "allow-related", "ip4"),
		rule(subnetGuardPriority, "reject", "ip4.dst == "+set(g.blocked)+" && ip4.dst != "+set(slices.Concat(inside, g.open))),
	}
	if len(g.dns) > 0 {
		// tcp.dst and udp.dst only match packets of their protocol.
		rules = append(rules, rule(subnetGuardPriority, "reject", "ip4.dst == "+set(g.dns)+" && (tcp.dst != 53 || udp.dst != 53 || ip.proto != {6, 17})"))
	}
	return rules
}

// guardSubnet puts the guard in a subnet that is about to be made. The database has the subnet already. It returns
// the other subnets that have to be written again: a VPC without a range of its own grows with each subnet.
func (p *NetworkProvisioner) guardSubnet(ctx context.Context, ovnVPCName string, subnet domain.Subnet, resource map[string]any) ([]domain.SubnetInside, error) {
	if p.guard == nil {
		return nil, nil
	}
	all, err := p.guard.lookup(ctx, ovnVPCName)
	if err != nil {
		return nil, fmt.Errorf("list the vpc's subnets: %w", err)
	}
	i := slices.IndexFunc(all, func(s domain.SubnetInside) bool { return s.OVNSubnetName == subnet.OVNSubnetName })
	if i < 0 {
		return nil, fmt.Errorf("subnet %s is not in vpc %s", subnet.OVNSubnetName, ovnVPCName)
	}
	resource["spec"].(map[string]any)["acls"] = p.guard.acls(all[i].CIDRs)
	if !slices.Contains(all[i].CIDRs, subnet.CIDR) {
		return nil, nil
	}
	return slices.Delete(all, i, i+1), nil
}

func (p *NetworkProvisioner) patchSubnetGuards(ctx context.Context, subnets []domain.SubnetInside) error {
	var errs []error
	for _, s := range subnets {
		patch := kubeOVNReference("Subnet", s.OVNSubnetName)
		patch["spec"] = map[string]any{"acls": p.guard.acls(s.CIDRs)}
		if err := p.applier.Patch(ctx, patch); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("guard subnet %s: %w", s.OVNSubnetName, err))
		}
	}
	return errors.Join(errs...)
}

// SyncSubnetGuards writes the guard to every subnet, for those from before it and for changed ranges. It goes on
// after a failure and returns all of them.
func (p *NetworkProvisioner) SyncSubnetGuards(ctx context.Context) error {
	if p == nil || p.applier == nil || p.guard == nil {
		return errors.New("subnet guards are not configured")
	}
	all, err := p.guard.lookup(ctx, "")
	if err != nil {
		return err
	}
	return p.patchSubnetGuards(ctx, all)
}

// rangePrefixes covers an IPv4 range with as few prefixes as it takes, as OVN has no ranges of addresses.
func rangePrefixes(r domain.IPRange) []string {
	number := func(a netip.Addr) uint64 { b := a.As4(); return uint64(binary.BigEndian.Uint32(b[:])) }
	var out []string
	for next, last := number(r.First), number(r.Last); next <= last; {
		size := min(bits.TrailingZeros64(next|1<<32), bits.Len64(last-next+1)-1)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(next))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(b), 32-size).String())
		next += 1 << size
	}
	return out
}
