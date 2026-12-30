package kubevirt

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// haproxyLab runs loadBalancerScript as a load balancer's pod does. The targets are on addresses of the same network
// namespace, which a second container holds.
type haproxyLab struct {
	*testing.T
	net, lb string
}

func podman(input string, args ...string) (string, error) {
	cmd := exec.Command("podman", args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (l haproxyLab) must(input string, args ...string) string {
	l.Helper()
	out, err := podman(input, args...)
	if err != nil {
		l.Fatalf("podman %.200q: %v\n%s", args, err, out)
	}
	return out
}

// newHAProxyLab has a failed reload tried again after so many seconds, then after 5 and 25 times as many.
func newHAProxyLab(t *testing.T, retry int) haproxyLab {
	image := os.Getenv("FJORD_HAPROXY_TEST_IMAGE")
	if image == "" {
		t.Skip("FJORD_HAPROXY_TEST_IMAGE is not set")
	}
	t.Parallel() // each has containers of its own
	name := fmt.Sprintf("fjord-haproxy-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	l := haproxyLab{t, name + "-net", name + "-lb"}
	t.Cleanup(func() {
		if t.Failed() {
			log, _ := podman("", "logs", "--tail", "60", l.lb)
			t.Logf("the load balancer's log:\n%s", log)
		}
		for _, container := range []string{l.lb, l.net} { // in this order: the first is in the network of the second
			if out, err := podman("", "rm", "-f", "-t", "0", container); err != nil {
				t.Logf("remove %s: %v %s", container, err, out)
			}
		}
	})
	l.must("", "run", "-d", "--name", l.net, "--memory", "256m", "--network=none", "--user=0", "--cap-add=NET_ADMIN", "--sysctl", "net.ipv4.ip_unprivileged_port_start=0", image, "sleep", "1200")
	targets := "defaults\n  mode http\n  timeout connect 5s\n  timeout client 1h\n  timeout server 1h\n"
	for i, address := range []string{"10.0.0.5", "10.0.0.6", "10.0.0.7", "10.0.0.8"} {
		targets += fmt.Sprintf("frontend t%d\n  bind %s:8080\n  http-request return status 200 content-type text/plain string %s\n", i, address, address)
	}
	l.must(targets, "exec", "-i", l.net, "sh", "-c", `ip link set lo up; for a in 5 6 7 8 252; do ip addr add 10.0.0.$a/32 dev lo; done; cat > /tmp/t.cfg; haproxy -D -f /tmp/t.cfg`)
	l.must("", "run", "-d", "--name", l.lb, "--memory", "512m", "--network", "container:"+l.net, "--user=99", "--cap-drop=ALL", "--tmpfs", "/cfg:mode=777", "--env", fmt.Sprintf("FJORD_RETRY_SECONDS=%d", retry), image,
		"/bin/sh", "-c", `until [ -e /cfg/haproxy.cfg ]; do sleep 0.1; done; exec /bin/sh -c "$0"`, loadBalancerScript)
	return l
}

func (l haproxyLab) write(config string) {
	l.Helper()
	l.must(config, "exec", "-i", l.lb, "sh", "-c", "cat > /cfg/new && mv /cfg/new /cfg/haproxy.cfg")
}

func (l haproxyLab) query(command string) string {
	l.Helper()
	out, _ := podman("", "exec", l.lb, "sh", "-c", `echo "$0" | nc -w 2 127.0.0.1 9999`, command)
	return out
}

// on returns the addresses of the targets that are on, as HAProxy tells them.
func (l haproxyLab) on() map[string]string {
	on := map[string]string{}
	for _, line := range strings.Split(l.query("show servers state"), "\n") {
		if f := strings.Fields(line); len(f) > 18 && f[0] != "#" {
			if flags, err := strconv.Atoi(f[6]); err == nil && flags&0x23 == 0 {
				on[f[3]] = f[4]
			}
		}
	}
	return on
}

func (l haproxyLab) waitOn(when string, want map[string]string) {
	l.Helper()
	var got map[string]string
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if got = l.on(); maps.Equal(got, want) {
			return
		}
	}
	l.Fatalf("%s: on are %v, want %v", when, got, want)
}

// waitAnswers waits until exactly these addresses answer.
func (l haproxyLab) waitAnswers(when string, want ...string) {
	l.Helper()
	var got string
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		got = l.must("", "exec", l.net, "sh", "-c", `for i in 1 2 3 4 5 6 7 8 9; do wget -q -T 5 -O - http://10.0.0.252/ || echo lost; echo; done | grep . | sort -u | tr '\n' ' '`)
		if got == strings.Join(want, " ") {
			return
		}
	}
	l.Fatalf("%s: %s answer, want %v", when, got, want)
}

func (l haproxyLab) open() int {
	l.Helper()
	n, _ := strconv.Atoi(l.must("", "exec", l.net, "sh", "-c", `netstat -tn | awk '$4 == "10.0.0.252:80" && $6 == "ESTABLISHED" { n++ } END { print n + 0 }'`))
	return n
}

func (l haproxyLab) logged(text string) int {
	l.Helper()
	return strings.Count(l.must("", "logs", l.lb), text)
}

func (l haproxyLab) waitLogged(text string, n int) {
	l.Helper()
	for deadline := time.Now().Add(60 * time.Second); l.logged(text) < n; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.Fatalf("%q is logged %d times, want %d", text, l.logged(text), n)
		}
	}
}

// waitTold waits until the last line about the config says this.
func (l haproxyLab) waitTold(when, want string) {
	l.Helper()
	told := ""
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		told = parseLoadBalancerLog(l.must("", "logs", "--tail", "40", l.lb)).config
		if told == want {
			return
		}
	}
	l.Fatalf("%s: the config is told as %q, want %q", when, told, want)
}

// neverRuns makes a config that HAProxy finds valid and cannot start with: it has an address that the pod does not have.
func neverRuns(config string) string {
	return strings.Replace(config, "\n  bind 10.0.0.252:", "\n  bind 10.0.0.9:79\n  bind 10.0.0.252:", 1)
}

func labConfig(b string) domain.LoadBalancer {
	lb := testLoadBalancer()
	lb.Listeners[0].Targets = []domain.LoadBalancerTarget{
		{ContainerID: "ctr-a", PrivateIP: "10.0.0.5"}, {ContainerID: "ctr-b", PrivateIP: b}, {VMID: "data-vm-c", PrivateIP: "10.0.0.7"},
	}
	return lb
}

func targetsOn(b string) map[string]string {
	on := map[string]string{"ctr-a": "10.0.0.5", "data-vm-c": "10.0.0.7"}
	if b != "" {
		on["ctr-b"] = b
	}
	return on
}

func otherSetting(config string) string {
	return strings.Replace(config, "timeout client-fin 1m", "timeout client-fin 59s", 1)
}

// Connections to the other targets live on while a target goes off, comes back and moves.
func TestTargetsChangeWithoutAReloadInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 2)
	l.write(BuildLoadBalancerConfig(labConfig("")))
	l.waitOn("at the start", targetsOn(""))
	l.waitAnswers("at the start", "10.0.0.5", "10.0.0.7")
	const connections = 8
	l.must("", "exec", "-d", l.net, "sh", "-c", fmt.Sprintf("for i in $(seq %d); do sleep 1000 | nc 10.0.0.252 80 > /dev/null & done; wait", connections))
	time.Sleep(time.Second)
	if n := l.open(); n != connections {
		t.Fatalf("%d connections are open", n)
	}
	address := ""
	for i := range 20 {
		address = []string{"10.0.0.6", "10.0.0.8", ""}[i%3]
		l.write(BuildLoadBalancerConfig(labConfig(address)))
		l.waitOn(fmt.Sprintf("change %d", i+1), targetsOn(address))
	}
	l.waitAnswers("after the changes", "10.0.0.5", "10.0.0.7", address)
	if n := l.open(); n != connections {
		t.Errorf("%d of %d connections are left after 20 changes", n, connections)
	}
	if n := l.logged("reload requested"); n != 0 {
		t.Errorf("%d reloads", n)
	}
	l.waitTold("after the changes", "applied")
	if n := l.logged("KLB config stale"); n != 0 {
		t.Errorf("told as not applied %d times while targets changed", n)
	}

	// Taken out of the listener, and put in again.
	gone := labConfig("")
	gone.Listeners[0].Targets = append(gone.Listeners[0].Targets[:1], gone.Listeners[0].Targets[2])
	l.write(BuildLoadBalancerConfig(gone))
	l.waitOn("taken out", targetsOn(""))
	l.write(BuildLoadBalancerConfig(labConfig("10.0.0.6")))
	l.waitOn("put in again", targetsOn("10.0.0.6"))
	if n, reloads := l.open(), l.logged("reload requested"); n != connections || reloads != 0 {
		t.Errorf("taken out and put in: %d connections, %d reloads", n, reloads)
	}

	// All off, and one of them on again.
	off := labConfig("")
	off.Listeners[0].Targets[0].PrivateIP, off.Listeners[0].Targets[2].PrivateIP = "", ""
	l.write(BuildLoadBalancerConfig(off))
	l.waitOn("all off", map[string]string{})
	off.Listeners[0].Targets[0].PrivateIP = "10.0.0.5"
	l.write(BuildLoadBalancerConfig(off))
	l.waitOn("one on", map[string]string{"ctr-a": "10.0.0.5"})
	l.waitAnswers("one on", "10.0.0.5")

	// The commands' socket is on the pod's own address only.
	if out, err := podman("", "exec", l.net, "nc", "-z", "-w", "2", "10.0.0.252", "9999"); err == nil {
		t.Errorf("the load balancer's address takes connections for the commands: %s", out)
	}
	if out := l.must("", "exec", l.net, "sh", "-c", `netstat -tln | awk '$4 ~ /:9999$/ { print $4 }' | sort -u`); out != "127.0.0.1:9999" {
		t.Errorf("the socket for commands is on %s", out)
	}
}

// What HAProxy runs is what counts, whatever became of the commands.
func TestTargetsAreRepairedInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 2)
	all := BuildLoadBalancerConfig(labConfig("10.0.0.6"))
	l.write(all)
	l.waitOn("at the start", targetsOn("10.0.0.6"))

	// Only some of the commands worked.
	l.query("set server l80-8080/ctr-a state maint; set server l80-8080/ctr-b addr 10.0.0.8 port 8080")
	l.waitOn("changed by half", targetsOn("10.0.0.6"))
	if n := l.logged("reload requested"); n != 0 {
		t.Errorf("%d reloads for what commands repair", n)
	}

	// HAProxy no longer has a target, so that commands cannot bring it back.
	l.write(BuildLoadBalancerConfig(labConfig("")))
	l.waitOn("off", targetsOn(""))
	if out := l.query("del server l80-8080/ctr-b"); !strings.Contains(out, "deleted") {
		t.Fatalf("delete: %s", out)
	}
	l.write(all)
	l.waitOn("on, which takes a reload", targetsOn("10.0.0.6"))
	l.waitAnswers("on, which takes a reload", "10.0.0.5", "10.0.0.6", "10.0.0.7")
	if n := l.logged("reload requested"); n != 1 {
		t.Errorf("%d reloads", n)
	}

	// Along with another setting, which takes a reload. The state saved for it is that from before.
	l.write(otherSetting(BuildLoadBalancerConfig(labConfig(""))))
	l.waitOn("off along with a setting", targetsOn(""))
	l.write(BuildLoadBalancerConfig(labConfig("10.0.0.8")))
	l.waitOn("on at another address along with a setting", targetsOn("10.0.0.8"))
	if n := l.logged("reload requested"); n != 3 {
		t.Errorf("%d reloads", n)
	}

	// A change that comes while HAProxy is being replaced.
	for i := range 4 {
		config := all
		if i%2 == 0 {
			config = otherSetting(all)
		}
		reloads := l.logged("reload requested")
		l.write(config)
		for l.logged("reload requested") == reloads {
			time.Sleep(20 * time.Millisecond)
		}
		off := BuildLoadBalancerConfig(labConfig(""))
		if i%2 == 0 {
			off = otherSetting(off)
		}
		l.write(off)
		time.Sleep(12 * time.Second) // until it has looked twice
		l.waitOn("off during a reload", targetsOn(""))
	}

	// The pod dies in the middle of a change.
	l.write(all)
	l.must("", "kill", "-s", "KILL", l.lb)
	l.must("", "start", l.lb)
	l.write(all)
	l.waitOn("started again", targetsOn("10.0.0.6"))

	// A target that was not there before, and a config of a version that left out targets that are off.
	more := labConfig("10.0.0.6")
	more.Listeners[0].Targets = append(more.Listeners[0].Targets, domain.LoadBalancerTarget{ContainerID: "ctr-d", PrivateIP: "10.0.0.8"})
	l.write(BuildLoadBalancerConfig(more))
	want := targetsOn("10.0.0.6")
	want["ctr-d"] = "10.0.0.8"
	l.waitOn("a new target", want)
	var older []string
	for _, line := range strings.Split(BuildLoadBalancerConfig(labConfig("")), "\n") {
		if !strings.HasSuffix(line, " disabled") && line != "  retries 9" {
			older = append(older, strings.Replace(line, "level admin", "level user", 1))
		}
	}
	l.write(strings.Join(older, "\n"))
	l.waitOn("a config of an older version", targetsOn(""))
	l.write(all)
	l.waitOn("back from an older version", targetsOn("10.0.0.6"))
	l.waitAnswers("back from an older version", "10.0.0.5", "10.0.0.6", "10.0.0.7")

	// HAProxy loses a target again and again: one reload, and one line that it did not help.
	l.write(all)
	l.waitOn("all on", targetsOn("10.0.0.6"))
	before, helpless := l.logged("reload requested"), "targets are not as configured after a reload either"
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline) && l.logged(helpless) == 0; time.Sleep(100 * time.Millisecond) {
		l.query("set server l80-8080/ctr-b state maint; del server l80-8080/ctr-b")
	}
	l.waitTold("lost again and again", "stale")
	time.Sleep(11 * time.Second)
	if n, lines := l.logged("reload requested")-before, l.logged(helpless); n != 1 || lines != 1 {
		t.Errorf("a target that is lost again and again: %d reloads, said %d times", n, lines)
	}
	l.write(otherSetting(all))
	l.waitOn("whole again", targetsOn("10.0.0.6"))
	l.waitTold("whole again", "applied")
	l.write(all)
	l.waitOn("as before", targetsOn("10.0.0.6"))

	// A name with a sign that no target has never gets into a command, though HAProxy would take it.
	reloads := l.logged("reload requested")
	l.write(strings.Replace(all, "server ctr-b", "server ctr_b", 1))
	l.waitOn("a name with another sign", map[string]string{"ctr-a": "10.0.0.5", "ctr_b": "10.0.0.6", "data-vm-c": "10.0.0.7"})
	l.write(strings.Replace(BuildLoadBalancerConfig(labConfig("")), "server ctr-b", "server ctr_b", 1))
	l.waitOn("off by a reload", targetsOn(""))
	if n := l.logged("reload requested") - reloads; n != 2 {
		t.Errorf("%d reloads for a name with another sign", n)
	}
}

// A valid config that HAProxy cannot start with is tried again, but not for ever, and the targets go on being followed.
func TestAFailedReloadIsTriedAgainInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 2)
	config := func(b, extra string) string {
		return strings.Replace(BuildLoadBalancerConfig(labConfig(b)), "  bind 10.0.0.252:80\n", "  bind 10.0.0.252:80\n"+extra, 1)
	}
	const more = "  bind 10.0.0.9:80\n" // an address that the pod does not have
	l.write(config("10.0.0.6", ""))
	l.waitAnswers("at the start", "10.0.0.5", "10.0.0.6", "10.0.0.7")
	l.must("", "exec", "-d", l.net, "sh", "-c", "sleep 1000 | nc 10.0.0.252 80 > /dev/null")

	l.write(config("10.0.0.6", more))
	l.waitLogged("reload failed", 1)
	l.waitTold("the reload failed", "stale")
	l.write(config("", more)) // a target goes off meanwhile
	l.waitOn("off though the config cannot be read", targetsOn(""))
	l.waitLogged("reload failed", 3)
	l.must("", "exec", l.net, "ip", "addr", "add", "10.0.0.9/32", "dev", "lo")
	for deadline := time.Now().Add(100 * time.Second); ; time.Sleep(time.Second) { // the last try comes 50 s after the one before
		if out, err := podman("", "exec", l.net, "wget", "-q", "-T", "2", "-O", "-", "http://10.0.0.9/"); err == nil && strings.HasPrefix(out, "10.0.0.") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the config was not read once it could be")
		}
	}
	if n := l.open(); n != 1 {
		t.Errorf("%d of 1 connections are open after the tries", n)
	}
	l.waitOn("after the tries", targetsOn(""))
	l.waitTold("after the tries", "applied")
	reloads := l.logged("reload requested")
	l.write(config("10.0.0.6", more))
	l.waitOn("on again", targetsOn("10.0.0.6"))
	if n := l.logged("reload requested"); n != reloads {
		t.Errorf("%d reloads for a target after the config was read", n-reloads)
	}
}

// One that never works is given up, and the next config is taken as ever.
func TestAConfigThatNeverRunsIsGivenUpInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 2)
	good := BuildLoadBalancerConfig(labConfig("10.0.0.6"))
	l.write(good)
	l.waitAnswers("at the start", "10.0.0.5", "10.0.0.6", "10.0.0.7")
	l.write(neverRuns(good))
	for deadline := time.Now().Add(3 * time.Minute); l.logged("is not tried again") == 0; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatal("it is still being tried")
		}
	}
	time.Sleep(15 * time.Second)
	if tries, given := l.logged("reload requested"), l.logged("is not tried again"); tries != 4 || given != 1 {
		t.Errorf("%d tries, given up %d times", tries, given)
	}
	l.waitAnswers("after giving up", "10.0.0.5", "10.0.0.6", "10.0.0.7")
	l.waitTold("after giving up", "stale")
	l.write(otherSetting(BuildLoadBalancerConfig(labConfig(""))))
	l.waitOn("the next config", targetsOn(""))
	l.waitAnswers("the next config", "10.0.0.5", "10.0.0.7")
	l.waitTold("the next config", "applied")
	l.write("no config")
	l.waitTold("one that HAProxy refuses", "stale")
	l.write(BuildLoadBalancerConfig(labConfig("10.0.0.6")))
	l.waitTold("after the refused one", "applied")
	if n := l.logged("reload requested"); n != 6 {
		t.Errorf("%d reloads", n)
	}
}

// While a config cannot be read, only what it shares with the one that runs is changed: the target port is in a listener's
// name, and the targets under the old name are not to go off for that.
func TestAFailedChangeOfTheTargetPortKeepsTheTargetsInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 60)
	l.write(BuildLoadBalancerConfig(labConfig("10.0.0.6")))
	l.waitAnswers("at the start", "10.0.0.5", "10.0.0.6", "10.0.0.7")
	other := labConfig("10.0.0.6")
	other.Listeners[0].TargetPort = 9090
	l.write(neverRuns(BuildLoadBalancerConfig(other)))
	l.waitLogged("reload failed", 1)
	time.Sleep(12 * time.Second) // until it has looked twice
	l.waitOn("the reload failed", targetsOn("10.0.0.6"))
	l.waitAnswers("the reload failed", "10.0.0.5", "10.0.0.6", "10.0.0.7")

	// Under the old name the targets still follow the config: with their new address, but with the port that runs.
	other.Listeners[0].Targets[1].PrivateIP = "10.0.0.8"
	l.write(neverRuns(BuildLoadBalancerConfig(other)))
	l.waitOn("at another address", targetsOn("10.0.0.8"))
	l.waitAnswers("at another address", "10.0.0.5", "10.0.0.7", "10.0.0.8")
	other.Listeners[0].Targets[1].PrivateIP = ""
	l.write(neverRuns(BuildLoadBalancerConfig(other)))
	l.waitOn("off", targetsOn(""))
	other.Listeners[0].Targets = other.Listeners[0].Targets[2:]
	l.write(neverRuns(BuildLoadBalancerConfig(other)))
	l.waitOn("taken out", map[string]string{"data-vm-c": "10.0.0.7"})
	l.waitAnswers("taken out", "10.0.0.7")
	if n := l.logged("reload requested"); n != 1 {
		t.Errorf("%d reloads", n)
	}
	// A listener on another port has nothing to do with it, and one that the config has no more goes on.
	other.Listeners[0].Port = 81
	l.write(neverRuns(BuildLoadBalancerConfig(other)))
	l.waitLogged("reload failed", 2)
	time.Sleep(6 * time.Second)
	l.waitOn("no listener on the port any more", map[string]string{"data-vm-c": "10.0.0.7"})
}

// Changes of targets are no reason to try a config again that could not be read.
func TestTargetsChangeWhileAConfigCannotBeReadInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 60)
	l.write(BuildLoadBalancerConfig(labConfig("10.0.0.6")))
	l.waitOn("at the start", targetsOn("10.0.0.6"))
	l.write(neverRuns(BuildLoadBalancerConfig(labConfig("10.0.0.6"))))
	l.waitLogged("reload failed", 1)
	for i := range 6 {
		address := []string{"", "10.0.0.8", "10.0.0.6"}[i%3]
		l.write(neverRuns(BuildLoadBalancerConfig(labConfig(address))))
		l.waitOn(fmt.Sprintf("change %d", i+1), targetsOn(address))
	}
	if n := l.logged("reload requested"); n != 1 {
		t.Errorf("%d reloads", n)
	}
}

// A reload that was given up on and works after all, when another config has come meanwhile, does not stay.
func TestALateReloadIsPutRightInHAProxy(t *testing.T) {
	l := newHAProxyLab(t, 60)
	config := BuildLoadBalancerConfig(labConfig("10.0.0.6"))
	l.write(config)
	l.waitOn("at the start", targetsOn("10.0.0.6"))
	master := func(signal string) {
		l.must("", "exec", l.lb, "sh", "-c", `for p in $(ls /proc | grep '^[0-9]' | sort -n); do
			case $(tr '\0' ' ' < /proc/$p/cmdline 2>/dev/null) in "haproxy -W"*) kill -s "$0" $p; exit;; esac
		done; exit 1`, signal)
	}
	master("STOP")
	other := labConfig("10.0.0.6")
	other.Listeners[0].Port = 81
	l.write(BuildLoadBalancerConfig(other))
	l.waitLogged("reload failed", 1)
	l.write(config)
	l.waitLogged("targets changed", 1)
	master("CONT")
	l.waitLogged("reload requested", 2)
	if n := l.logged("reload failed"); n != 1 {
		t.Errorf("%d reloads failed", n)
	}
	l.waitAnswers("put right", "10.0.0.5", "10.0.0.6", "10.0.0.7")
}
