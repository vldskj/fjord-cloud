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

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Every subnet refuses new connections from its VMs and containers to the ranges of the cluster and the networks
// around it, whichever gateway they would leave by. kube-ovn puts a subnet's ACLs in the same OVN tier as security
// groups, whose rules go up to priority 18484, so no group can open what this one closes. For the same reason what
// stays open is left out of the match and not allowed by a rule of its own, which would open it past the groups.
const subnetGuardPriority = 30000

// guardedPackets are those the guard judges. OVN does not track what comes back from the VPC's router, which may be a
// VM's answer to a client in a blocked range on its way to the gateway; the VM's own port has judged it before. It
// does not track these other two from a VM either, and the router passes them on.
const guardedPackets = "(ct.trk || eth.mcast || udp.dst == 547) && "

// SubnetInsideLookup lists the subnets of a VPC, by its cluster name.
type SubnetInsideLookup func(ctx context.Context, ovnVPCName string) ([]domain.SubnetInside, error)

type subnetGuard struct {
	blocked []string
	open    []string // what is open in the blocked ranges: floating IPs, and the DNS servers, of which only DNS is
	dns     []string // the DNS servers in the blocked ranges
	lookup  SubnetInsideLookup
}

// UseSubnetGuard closes blocked to every subnet, except the subnets of its VPC, DNS to dnsServers and the floating IPs.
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

// acls are the rules of a subnet in a VPC of the subnets inside. They have to be in the language of OVN, which drops a
// rule it cannot read; TestSubnetGuardInOVN has it read them.
func (g *subnetGuard) acls(inside []string) []any {
	rule := func(priority int64, action, match string) any {
		return map[string]any{"direction": "from-lport", "priority": priority, "action": action, "match": match}
	}
	set := func(values []string) string { return "{" + strings.Join(values, ", ") + "}" }
	rules := []any{
		// This lets through what is let through anyway. It makes OVN track connections, also in a subnet without
		// security groups, so that answers to a client in a blocked range are no new connections.
		rule(1, "allow-related", "ip4"),
		rule(subnetGuardPriority, "reject", guardedPackets+"ip4.dst == "+set(g.blocked)+" && ip4.dst != "+set(slices.Concat(inside, g.open))),
	}
	if len(g.dns) > 0 {
		// tcp.dst and udp.dst only match packets of their protocol, and ip.proto cannot be compared with "!=".
		rules = append(rules, rule(subnetGuardPriority, "reject", guardedPackets+"ip4.dst == "+set(g.dns)+" && (tcp.dst != 53 || udp.dst != 53 || ip.proto == {1, 2, 4, 41, 47, 50, 51, 132})"))
	}
	return rules
}

// guardSubnet puts the guard in a subnet that is about to be made. The database has the subnet already. It returns
// the other subnets of the VPC, which have to open to the new one.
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
	return slices.Delete(all, i, i+1), nil
}

// writeSubnetGuards goes on after a failure and returns all of them, and apart from them what kube-ovn has against
// the subnets.
func (p *NetworkProvisioner) writeSubnetGuards(ctx context.Context, subnets []domain.SubnetInside) (problems, failures error) {
	for _, s := range subnets {
		problem, err := p.applier.SetSubnetACLs(ctx, s.OVNSubnetName, p.guard.acls(s.CIDRs))
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("guard subnet %s: %w", s.OVNSubnetName, err))
		}
		if problem != "" {
			problems = errors.Join(problems, fmt.Errorf("kube-ovn on subnet %s: %s", s.OVNSubnetName, problem))
		}
	}
	return problems, failures
}

// SyncSubnetGuards writes the guard to the subnets of a VPC that do not have it as it should be. The caller holds
// the lock of the VPC, as a list from before a new subnet would close the others to it.
func (p *NetworkProvisioner) SyncSubnetGuards(ctx context.Context, ovnVPCName string) error {
	if p == nil || p.applier == nil || p.guard == nil {
		return nil
	}
	all, err := p.guard.lookup(ctx, ovnVPCName)
	if err != nil {
		return err
	}
	return errors.Join(p.writeSubnetGuards(ctx, all))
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
