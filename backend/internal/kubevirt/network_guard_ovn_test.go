package kubevirt

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// ovnGroupACLs writes a group as kube-ovn v1.16.14 does (pkg/ovs/ovn-nb-acl.go, newSgRuleACL).
func ovnGroupACLs(portGroup string, group map[string]any) []string {
	var out []string
	add := func(direction, port, side string, rules any) {
		for _, r := range rules.([]any) {
			r := r.(map[string]any)
			match := fmt.Sprintf("%s == @%s && ip4 && ip4.%s == %s", port, portGroup, side, r["remoteAddress"])
			switch protocol := r["protocol"].(string); protocol {
			case "icmp":
				match += " && icmp4"
			case "tcp", "udp":
				match += fmt.Sprintf(" && %d <= %s.dst <= %d", r["portRangeMin"], protocol, r["portRangeMax"])
			}
			action := map[any]string{"allow": "allow-related", "drop": "drop"}[r["policy"]]
			out = append(out, fmt.Sprintf("ovn-nbctl --id=@a create acl direction=%s priority=%d tier=2 action=%s 'match=%q' -- add port_group %s acls @a",
				direction, 18484-r["priority"].(int64), action, match, portGroup))
		}
	}
	spec := group["spec"].(map[string]any)
	add("to-lport", "outport", "src", spec["ingressRules"])
	add("from-lport", "inport", "dst", spec["egressRules"])
	return out
}

// TestNetworkGuardInOVN has OVN judge the groups by themselves, on a subnet without rules of its own. It needs what
// TestSubnetGuardInOVN needs.
func TestNetworkGuardInOVN(t *testing.T) {
	image := os.Getenv("FJORD_OVN_TEST_IMAGE")
	if image == "" {
		t.Skip("FJORD_OVN_TEST_IMAGE is not set")
	}
	const gateway = "00:00:00:00:00:03"
	macs := map[string]string{"grouped": "00:00:00:00:00:05", "bare": "00:00:00:00:00:06"}
	addresses := map[string]string{"grouped": "10.1.0.5", "bare": "10.1.0.6"}
	script := []string{
		"set -e; cd /tmp; for d in nb sb; do ovsdb-tool create $d.db /usr/share/ovn/ovn-$d.ovsschema; ovsdb-server --detach --no-chdir --pidfile=$d.pid --unixctl=$d.ctl --remote=punix:/tmp/$d.sock $d.db; done",
		"export OVN_NB_DB=unix:/tmp/nb.sock OVN_SB_DB=unix:/tmp/sb.sock; ovn-nbctl init; ovn-sbctl init",
		"ovn-northd --detach --no-chdir --pidfile=/tmp/northd.pid --unixctl=/tmp/northd.ctl --ovnnb-db=$OVN_NB_DB --ovnsb-db=$OVN_SB_DB",
		"ovn-nbctl ls-add s -- lsp-add s gw -- lsp-set-addresses gw '" + gateway + " 10.1.0.9'",
	}
	p := withNetworkGuard(guardedProvisioner(nil))
	web := domain.SecurityGroupDetail{Rules: []domain.SecurityGroupRule{
		{Direction: "outbound", Protocol: "all", RemoteCIDR: ptr("0.0.0.0/0")},
		{Direction: "inbound", Protocol: "tcp", PortMin: ptr(22), PortMax: ptr(22), RemoteCIDR: ptr("0.0.0.0/0")},
	}}
	groups := map[string]map[string]any{
		"drop": p.networkGuardDrop(domain.VPCRanges{ID: "platform-web", CIDRs: []string{"10.1.0.0/16"}}),
		"open": networkGuardOpen(), "web": BuildSecurityGroupResource(web),
	}
	ports := map[string][]string{"grouped": {"web", "drop"}, "bare": {"open", "drop"}}
	for port := range ports {
		script = append(script, fmt.Sprintf("ovn-nbctl lsp-add s %s -- lsp-set-addresses %s '%s %s'", port, port, macs[port], addresses[port]))
	}
	for name, group := range groups {
		members := ""
		for port, of := range ports {
			if strings.Contains(strings.Join(of, " "), name) {
				members += " " + port
			}
		}
		script = append(script, "ovn-nbctl pg-add "+name+members)
		script = append(script, ovnGroupACLs(name, group)...)
	}
	// What kube-ovn has on every port with a group.
	script = append(script, "ovn-nbctl pg-add denyall grouped bare",
		"ovn-nbctl --id=@a create acl direction=to-lport priority=2003 tier=2 action=drop 'match=\"outport == @denyall && ip\"' -- add port_group denyall acls @a",
		"ovn-nbctl --id=@a create acl direction=from-lport priority=2003 tier=2 action=drop 'match=\"inport == @denyall && ip\"' -- add port_group denyall acls @a",
		"ovn-nbctl --wait=sb sync")
	type packet struct {
		name, match, state  string
		in                  bool // to the port, not from it
		grouped, bareOpened bool
	}
	to := func(address, rest string) string { return "ip4.src == VM && ip4.dst == " + address + " && " + rest }
	from := func(address, rest string) string { return "ip4.dst == VM && ip4.src == " + address + " && " + rest }
	packets := []packet{
		{"the internet", to("8.8.4.4", "tcp.dst == 443"), "new", false, true, true},
		{"a blocked range", to("172.31.50.9", "tcp.dst == 8443"), "new", false, false, false},
		{"the pods", to("10.244.1.5", "tcp.dst == 80"), "new", false, false, false},
		{"another subnet of the vpc", to("10.1.2.7", "tcp.dst == 80"), "new", false, true, true},
		{"a floating ip", to("172.31.50.101", "tcp.dst == 22"), "new", false, true, true},
		{"dns", to("172.31.0.2", "udp.dst == 53"), "new", false, true, true},
		{"dns over tcp", to("172.31.0.2", "tcp.dst == 53"), "new", false, true, true},
		{"another tcp port of the dns server", to("172.31.0.2", "tcp.dst == 22"), "new", false, false, false},
		{"another udp port of the dns server", to("172.31.0.2", "udp.dst == 111"), "new", false, false, false},
		{"ping to the dns server", to("172.31.0.2", "icmp4.type == 8"), "new", false, false, false},
		{"an answer into a blocked range", to("172.31.50.5", "tcp.dst == 40000"), "est,rpl", false, true, true},
		{"ssh from a blocked range", from("172.31.50.5", "tcp.dst == 22"), "new", true, true, true},
		{"a port the group does not allow", from("8.8.4.4", "tcp.dst == 80"), "new", true, false, true},
	}
	type trace struct {
		what, output string
		passes       bool
	}
	var traces []trace
	for _, port := range []string{"grouped", "bare"} {
		for _, x := range packets {
			passes, inport, source, destination, output := x.grouped, port, macs[port], gateway, "gw"
			if port == "bare" {
				passes = x.bareOpened
			}
			if x.in {
				inport, source, destination, output = "gw", gateway, macs[port], port
			}
			traces = append(traces, trace{port + ": " + x.name, output, passes})
			script = append(script, fmt.Sprintf("echo '### '; ovn-trace --minimal --ct=%s --ct=%s s 'inport == %q && eth.src == %s && eth.dst == %s && ip.ttl == 64 && %s'",
				x.state, x.state, inport, source, destination, strings.ReplaceAll(x.match, "VM", addresses[port])))
		}
	}
	out, err := exec.Command("podman", "run", "--rm", "--network=none", "--entrypoint=bash", image, "-c", strings.Join(script, "\n")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := strings.Split(string(out), "### ")[1:]
	if len(got) != len(traces) {
		t.Fatalf("%d traces for %d packets\n%s", len(got), len(traces), out)
	}
	for i, x := range traces {
		if passes := strings.Contains(got[i], fmt.Sprintf("output(%q)", x.output)); passes != x.passes {
			t.Errorf("%s: passes = %v\n%s", x.what, passes, got[i])
		}
	}
}
