package kubevirt

import (
	_ "embed"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// loadBalancerConfigHeader is the part every load balancer shares. The stats socket is on TCP because the
// image has no tool for a unix socket. It takes commands, for loadBalancerScript, so it must stay on the pod's own address. A
// reload reads the old process's target states from the state file: without them every target would start as not checked yet.
// Connections are not logged: the API reads the target states from the last lines of the pod's log.
//
// The numbers belong together with the pod's memory limit of 512Mi. A connection whose receiver has stopped
// reading fills kernel socket buffers, which count toward it. Measured with 1000 connections: 106 KB for a
// download, 141 KB for an upload, 229 KB when both ways stall, and 18 MB for HAProxy itself. That makes an
// estimated 225, 293 and 465 MB for maxconn of them. Downloads are held down by notsent-lowat, which leaves a fast
// one its window. Uploads have only the receive buffer for that, which limits one connection to about 1.2 MB/s at a
// round trip of 30 ms. Each thread takes memory too, and HAProxy would start one for every core of the node.
//
// An idle connection may stay for an hour, with keepalives to find peers that are gone. On the target's side
// tcp-ut below ends a connection a minute after its last answer, so several probes have to fit in that. A
// connection one side has closed gets a minute: the other side may be a hung server.
//
// A target is in the same VPC and takes a connection within milliseconds, or after a second when a packet was lost. One that
// was turned off answers nothing, and each new connection to it waits for "timeout connect" before it goes to another.
const loadBalancerConfigHeader = `global
  maxconn 2000
  nbthread 4
  mworker-max-reloads 4
  max-spread-checks 100
  tune.notsent-lowat.client 16384
  tune.notsent-lowat.server 16384
  tune.rcvbuf.client 32768
  tune.rcvbuf.server 16384
  stats socket ipv4@127.0.0.1:9999 level admin
  server-state-file /tmp/server-state

defaults
  mode tcp
  timeout connect 2s
  timeout client 1m
  timeout server 1m
  timeout tunnel 1h
  timeout client-fin 1m
  timeout server-fin 1m
  option clitcpka
  option srvtcpka
  clitcpka-idle 2m
  srvtcpka-idle 20s
  srvtcpka-intvl 10s
  load-server-state-from-file global
`

// loadBalancerScript is what the pod runs.
//
//go:embed load_balancer.sh
var loadBalancerScript string

var haproxyAlgorithms = map[string]string{
	domain.AlgorithmRoundRobin:       "roundrobin",
	domain.AlgorithmLeastConnections: "leastconn",
	domain.AlgorithmSourceIP:         "source",
}

// haproxyServerName is what a VM or container ID looks like. Nothing else may get into the config as a server's name.
var haproxyServerName = regexp.MustCompile(`^[a-z0-9-]+$`)

// BuildLoadBalancerConfig builds the HAProxy config of a load balancer. A target without an address is in it as one that is
// off: a target that goes on, off or to another address then changes only its own line in a way that takes no reload, which
// would cut the open connections of all targets after a few times.
// It holds only parsed addresses, numbers and target IDs, never text a user wrote.
func BuildLoadBalancerConfig(lb domain.LoadBalancer) string {
	var b strings.Builder
	b.WriteString(loadBalancerConfigHeader)
	for _, l := range lb.Listeners {
		// The target port is in the name so that changing it starts with fresh states: HAProxy finds a server's
		// saved state by name, and takes the port from there over the one in the config.
		fmt.Fprintf(&b, "\nlisten l%d-%d\n  bind %s:%d\n  balance %s\n", l.Port, l.TargetPort, lb.PrivateIP, l.Port, haproxyAlgorithms[l.Algorithm])
		// A target that is turned off or dies counts as up until three checks have failed. A connection it does not take
		// goes to another target after "timeout connect", or at once when it is refused; nothing the client sent has gone
		// out by then.
		//
		// source would pick the same target again, but for a consistent hash. That also leaves the clients of the other
		// targets where they are when one comes or goes. The place of a target follows from its address, not from where
		// it is in the list, and the weight gives each enough places for even shares.
		placed := ""
		if l.Algorithm == domain.AlgorithmSourceIP {
			b.WriteString("  hash-type consistent\n")
			placed = " hash-key addr weight 20"
		}
		// Without another target to go to, ten tries of "timeout connect" give one that is gone 20 seconds to come back. One
		// that refuses is tried once a second, for 9 seconds. It is the same for any number of targets, as only a reload
		// changes it.
		b.WriteString("  option redispatch 1\n  retries 9\n")
		for _, t := range l.Targets {
			if !haproxyServerName.MatchString(t.ID()) {
				continue
			}
			// It starts down until a first check succeeds. tcp-ut ends a connection whose target has taken no data
			// for a minute: HAProxy does not notice when the client of such a connection leaves.
			options := "check inter 5s fall 3 rise 2 init-state down tcp-ut 1m" + placed
			addr, err := netip.ParseAddr(t.PrivateIP)
			// An address must not lead back into the pod.
			if err != nil || t.PrivateIP == lb.PrivateIP || !addr.Is4() || !addr.IsGlobalUnicast() {
				addr = netip.IPv4Unspecified()
				options += " disabled"
			}
			fmt.Fprintf(&b, "  server %s %s:%d %s\n", t.ID(), addr, l.TargetPort, options)
		}
	}
	return b.String()
}
