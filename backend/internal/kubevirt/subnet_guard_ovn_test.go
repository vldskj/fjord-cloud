package kubevirt

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestSubnetGuardInOVN has OVN itself judge the guard: OVN drops a rule it cannot parse without telling kube-ovn. CI
// runs it; it needs podman and the kube-ovn image:
//
//	FJORD_OVN_TEST_IMAGE=docker.io/kubeovn/kube-ovn:v1.16.14 go test ./internal/kubevirt -run InOVN
func TestSubnetGuardInOVN(t *testing.T) {
	image := os.Getenv("FJORD_OVN_TEST_IMAGE")
	if image == "" {
		t.Skip("FJORD_OVN_TEST_IMAGE is not set")
	}
	const vm, router, gateway, broadcast, multicast = "00:00:00:00:00:01", "00:00:00:00:00:02", "00:00:00:00:00:03", "ff:ff:ff:ff:ff:ff", "01:00:5e:00:00:01"
	script := []string{
		"set -e; cd /tmp; for d in nb sb; do ovsdb-tool create $d.db /usr/share/ovn/ovn-$d.ovsschema; ovsdb-server --detach --no-chdir --pidfile=$d.pid --unixctl=$d.ctl --remote=punix:/tmp/$d.sock $d.db; done",
		"export OVN_NB_DB=unix:/tmp/nb.sock OVN_SB_DB=unix:/tmp/sb.sock; ovn-nbctl init; ovn-sbctl init",
		"ovn-northd --detach --no-chdir --pidfile=/tmp/northd.pid --unixctl=/tmp/northd.ctl --ovnnb-db=$OVN_NB_DB --ovnsb-db=$OVN_SB_DB",
		"ovn-nbctl lr-add r -- lrp-add r r-s " + router + " 10.1.0.1/24 -- ls-add s -- lsp-add s s-r -- lsp-set-type s-r router -- lsp-set-addresses s-r router -- lsp-set-options s-r router-port=r-s",
		"ovn-nbctl lsp-add s vm -- lsp-set-addresses vm '" + vm + " 10.1.0.5' -- lsp-add s gw -- lsp-set-addresses gw '" + gateway + " 10.1.0.9'",
	}
	p := guardedProvisioner(&recordingApplier{})
	for _, a := range p.guard.acls([]string{"10.1.0.0/24", "10.1.2.0/24"}) {
		a := a.(map[string]any)
		script = append(script, fmt.Sprintf("ovn-nbctl --id=@a create acl direction=%v priority=%v tier=2 action=%v 'match=%q' -- add logical_switch s acls @a", a["direction"], a["priority"], a["action"], a["match"]))
	}
	script = append(script, "ovn-nbctl --wait=sb sync")
	type packet struct {
		name, from, mac, match string
		state                  string // of the connection, for OVN's connection tracking
		passes                 bool
	}
	tcp := func(address string, port int) string {
		return fmt.Sprintf("ip4.dst == %s && tcp.dst == %d", address, port)
	}
	udp := func(address string, port int) string {
		return fmt.Sprintf("ip4.dst == %s && udp.dst == %d", address, port)
	}
	packets := []packet{
		{"the internet", "vm", gateway, tcp("8.8.4.4", 443), "new", true},
		{"a blocked range", "vm", gateway, tcp("172.31.50.9", 8443), "new", false},
		{"a blocked range by broadcast", "vm", broadcast, tcp("172.31.50.9", 8443), "new", false},
		{"a blocked range by multicast", "vm", multicast, tcp("172.31.50.9", 8443), "new", false},
		{"a blocked range from the port of dhcpv6", "vm", gateway, "ip4.dst == 172.31.50.9 && udp.src == 546 && udp.dst == 547", "new", false},
		{"another subnet", "vm", gateway, tcp("10.1.2.7", 80), "new", true},
		{"an address of the vpc in no subnet", "vm", gateway, tcp("10.1.9.7", 80), "new", false},
		{"a floating ip", "vm", gateway, tcp("172.31.50.101", 22), "new", true},
		{"dns", "vm", gateway, udp("172.31.0.2", 53), "new", true},
		{"dns over tcp", "vm", gateway, tcp("172.31.0.2", 53), "new", true},
		{"another tcp port of the dns server", "vm", gateway, tcp("172.31.0.2", 22), "new", false},
		{"another udp port of the dns server", "vm", gateway, udp("172.31.0.2", 111), "new", false},
		{"ping to the dns server", "vm", gateway, "ip4.dst == 172.31.0.2 && icmp4.type == 8", "new", false},
		{"an answer into a blocked range", "vm", gateway, tcp("172.31.50.5", 40000), "est,rpl", true},
		{"that answer on its way from the router to the gateway", "s-r", gateway, tcp("172.31.50.5", 40000), "", true},
	}
	for _, x := range packets {
		source := vm
		if x.from != "vm" {
			source = router
		}
		state := ""
		if x.state != "" {
			state = "--ct=" + x.state + " --ct=" + x.state
		}
		script = append(script, fmt.Sprintf("echo '### %s'; ovn-trace --minimal %s s 'inport == %q && eth.src == %s && eth.dst == %s && ip4.src == 10.1.0.5 && ip.ttl == 64 && %s'",
			x.name, state, x.from, source, x.mac, x.match))
	}
	out, err := exec.Command("podman", "run", "--rm", "--network=none", "--entrypoint=bash", image, "-c", strings.Join(script, "\n")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	traces := strings.Split(string(out), "### ")[1:]
	if len(traces) != len(packets) {
		t.Fatalf("%d traces for %d packets\n%s", len(traces), len(packets), out)
	}
	for i, x := range packets {
		if passes := strings.Contains(traces[i], `output("gw")`); passes != x.passes {
			t.Errorf("%s: passes = %v\n%s", x.name, passes, traces[i])
		}
	}
}
