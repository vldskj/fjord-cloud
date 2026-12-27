//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var (
	gvrNATGateway = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpc-nat-gateways"}
	gvrEIP        = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "iptables-eips"}
	gvrFIPRule    = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "iptables-fip-rules"}
)

type floatingIPView struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Status  string `json:"status"`
	Target  *struct {
		ID        string `json:"id"`
		PrivateIP string `json:"privateIp"`
	} `json:"target"`
}

// expectClosed checks that a VM cannot connect to the nodes, nor to what FJORD_E2E_CLOSED lists as address:port.
func (e *env) expectClosed(t *testing.T, guest *console, when string) {
	t.Helper()
	nodes, err := e.kube.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	places := strings.Fields(os.Getenv("FJORD_E2E_CLOSED"))
	for _, node := range nodes.Items {
		addresses, _, _ := unstructured.NestedSlice(node.Object, "status", "addresses")
		for _, a := range addresses {
			if a := a.(map[string]any); a["type"] == "InternalIP" {
				places = append(places, fmt.Sprintf("%v:6443", a["address"]), fmt.Sprintf("%v:10250", a["address"]))
			}
		}
	}
	for _, place := range places {
		host, port, _ := strings.Cut(place, ":")
		if rc, _ := guest.run(fmt.Sprintf("nc -w 3 %s %s </dev/null >/dev/null 2>&1", host, port), 15*time.Second); rc == 0 {
			t.Errorf("%s: the vm connects to port %s of a machine inside", when, port)
		}
	}
	t.Logf("%s: tried %d places", when, len(places))
}

// expectOpenFromNodes connects from a pod on each node, which leaves with the node's address. The node that has the
// address itself cannot reach it this way, so one node is enough.
func (e *env) expectOpenFromNodes(t *testing.T, address string, port int) {
	t.Helper()
	core := newLBCluster(t, e).core.CoreV1()
	ctx := context.Background()
	nodes, err := core.Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for i, node := range nodes.Items {
		name := fmt.Sprintf("e2e-reach-%d-%d", time.Now().Unix()%100000, i)
		_, err := core.Pods("default").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{
			NodeName: node.Name, RestartPolicy: corev1.RestartPolicyNever, Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{Name: "nc", Image: "docker.io/library/postgres:16-alpine",
				Command: []string{"sh", "-c", fmt.Sprintf("for i in 1 2 3 4 5 6 7 8 9 10; do nc -w 3 %s %d </dev/null | grep -q SSH && exit 0; sleep 2; done; exit 1", address, port)}}},
		}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := core.Pods("default").Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Error(err)
			}
		})
		names = append(names, name)
	}
	open := 0
	eventually(t, 3*time.Minute, "the pods to have tried", func() (bool, string) {
		open = 0
		ended := 0
		var phases []string
		for _, name := range names {
			pod, err := core.Pods("default").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			phases = append(phases, string(pod.Status.Phase))
			switch pod.Status.Phase {
			case corev1.PodSucceeded:
				open++
				ended++
			case corev1.PodFailed:
				ended++
			}
		}
		return ended == len(names), strings.Join(phases, " ")
	})
	t.Logf("a private client: %d of %d nodes connect to the floating ip", open, len(names))
	if open == 0 {
		t.Error("no client with a private address of its own connects to the floating ip")
	}
}

// touchSubnet has kube-ovn write a subnet again a number of times, as it does whenever an address is reserved. It
// logs how often the guest got through to a closed place meanwhile: kube-ovn takes the rules away for a moment.
func (e *env) touchSubnet(t *testing.T, guest *console, name string, times int) {
	t.Helper()
	first, _, _ := strings.Cut(os.Getenv("FJORD_E2E_CLOSED"), " ")
	if host, port, ok := strings.Cut(first, ":"); ok {
		guest.run(fmt.Sprintf("rm -f /tmp/stop /tmp/gap; (n=0; ok=0; while [ ! -f /tmp/stop ]; do n=$((n+1)); nc -w 1 %s %s </dev/null >/dev/null 2>&1 && ok=$((ok+1)); done; echo $ok of $n > /tmp/gap) & true", host, port), 10*time.Second)
		defer func() {
			_, out := guest.run("touch /tmp/stop; sleep 3; cat /tmp/gap", 15*time.Second)
			t.Logf("while the subnet changed %d times the guest got through: %s", times+1, out)
		}()
	}
	subnets := e.kube.Resource(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "subnets"})
	subnet, err := subnets.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kept, _, _ := unstructured.NestedStringSlice(subnet.Object, "spec", "excludeIps")
	prefix := strings.TrimSuffix(kept[0], kept[0][strings.LastIndex(kept[0], ".")+1:])
	write := func(ips []string) {
		raw, _ := json.Marshal(map[string]any{"spec": map[string]any{"excludeIps": ips}})
		if _, err := subnets.Patch(context.Background(), name, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
	}
	for i := range times {
		write(append(slices.Clone(kept), fmt.Sprintf("%s%d", prefix, 200+i)))
	}
	write(kept)
}

// TestFloatingIPs puts two VMs in two VPCs, gives each a floating IP and connects one to the other: the VPCs
// share nothing but the external network.
func TestFloatingIPs(t *testing.T) {
	e := newEnv(t)
	var health struct {
		FloatingIPs bool `json:"floatingIps"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if !health.FloatingIPs {
		t.Skip("the cluster has no floating IP range")
	}
	const base = "/projects/platform"
	stamp := time.Now().Unix() % 100000
	octet := 150 + rand.Intn(50)

	get := func(id string) floatingIPView {
		t.Helper()
		var list struct {
			Data []floatingIPView `json:"data"`
		}
		e.mustCall(t, http.MethodGet, base+"/floating-ips", nil, http.StatusOK, &list)
		for _, f := range list.Data {
			if f.ID == id {
				return f
			}
		}
		t.Fatalf("floating ip %s is not listed", id)
		return floatingIPView{}
	}
	allocate := func() floatingIPView {
		t.Helper()
		var f struct {
			Data floatingIPView `json:"data"`
		}
		e.mustCall(t, http.MethodPost, base+"/floating-ips", nil, http.StatusCreated, &f)
		t.Cleanup(func() { e.releaseFloatingIP(t, base, f.Data.ID) })
		return f.Data
	}
	// ourObjects names the cluster's gateways, EIPs and rules, to see that the test leaves none behind.
	ourObjects := func() map[string]bool {
		t.Helper()
		out := map[string]bool{}
		for _, gvr := range []schema.GroupVersionResource{gvrNATGateway, gvrEIP, gvrFIPRule} {
			list, err := e.list(gvr)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range list {
				if strings.HasPrefix(name, "fjord-fip") {
					out[gvr.Resource+"/"+name] = true
				}
			}
		}
		return out
	}
	before := ourObjects()

	type side struct{ network, vm string }
	setUp := func(role string, octet int) side {
		t.Helper()
		name := fmt.Sprintf("fip%s%d", role, stamp)
		s := side{network: "platform-" + name}
		e.mustCall(t, http.MethodPost, base+"/networks", map[string]any{
			"name": name, "cidr": fmt.Sprintf("10.%d.0.0/16", octet),
			"subnets": []map[string]string{{"name": "a", "cidr": fmt.Sprintf("10.%d.1.0/24", octet), "type": "public"}},
		}, http.StatusCreated, nil)
		t.Cleanup(func() { e.deleteNetwork(t, base+"/networks/"+s.network) })
		t.Cleanup(func() { e.deleteSubnets(t, base+"/networks/"+s.network+"/subnets") })
		s.vm = e.createVM(t, "platform", name, s.network+"-a")
		return s
	}
	client, server := setUp("c", octet), setUp("s", octet+1)
	e.waitRunning(t, "platform", client.vm)
	e.waitRunning(t, "platform", server.vm)

	clientIP, serverIP := allocate(), allocate()
	if clientIP.Address == serverIP.Address {
		t.Fatalf("both got %s", clientIP.Address)
	}
	attach := func(f floatingIPView, vm string) {
		t.Helper()
		start := time.Now()
		eventually(t, time.Minute, "the vm to have an address", func() (bool, string) {
			code := e.call(t, http.MethodPut, base+"/floating-ips/"+f.ID+"/target", map[string]string{"type": "vm", "id": vm}, nil)
			return code == http.StatusOK, fmt.Sprint(code)
		})
		eventually(t, 2*time.Minute, "floating ip "+f.Address+" to be ready", func() (bool, string) {
			now := get(f.ID)
			return now.Status == "Ready", now.Status
		})
		t.Logf("%s on %s ready after %s", f.Address, vm, time.Since(start).Round(time.Second))
	}
	guest := e.openConsole(t, "platform", client.vm)
	guest.login()
	guest.waitForDefaultRoute()
	// The VM goes on reaching the internet while its VPC's first gateway is made: new connections, and a ping from before.
	guest.run(`(while [ ! -f /tmp/stop ]; do nc -w 1 1.1.1.1 443 </dev/null >/dev/null 2>&1 && cut -d' ' -f1 /proc/uptime; usleep 200000; done >/tmp/new 2>/dev/null &) ; (ping -i 0.2 8.8.8.8 | while read -r l; do case $l in *seq=*) cut -d' ' -f1 /proc/uptime;; esac; done >/tmp/going 2>/dev/null &)`, 10*time.Second)
	time.Sleep(5 * time.Second)
	attach(clientIP, client.vm)
	time.Sleep(10 * time.Second)
	for _, file := range []string{"new", "going"} {
		_, out := guest.run("touch /tmp/stop; (cat /tmp/"+file+"; cut -d' ' -f1 /proc/uptime) | awk 'NR > 1 && $1 - l > m { m = $1 - l } { l = $1 } END { printf \"LONGEST=%d.\\n\", m * 1000 }'", 15*time.Second)
		found := regexp.MustCompile(`LONGEST=(\d+)\.`).FindStringSubmatch(out)
		if found == nil {
			t.Errorf("no times of %s: %s", file, out)
			continue
		}
		longest, _ := strconv.Atoi(found[1])
		if longest > 3000 {
			t.Errorf("attaching the vpc's first floating ip: nothing of %s for %d ms", file, longest)
		}
		t.Logf("while the vpc's first floating ip was attached: nothing of %s for %d ms at most", file, longest)
	}
	guest.run("killall ping", 10*time.Second)
	// Detached while kube-ovn is still making the VPC's first gateway: the address must stay usable.
	e.mustCall(t, http.MethodPut, base+"/floating-ips/"+serverIP.ID+"/target", map[string]string{"type": "vm", "id": server.vm}, http.StatusOK, nil)
	e.mustCall(t, http.MethodDelete, base+"/floating-ips/"+serverIP.ID+"/target", nil, http.StatusOK, nil)
	attach(serverIP, server.vm)

	expectSSH := func(timeout time.Duration, when string, want bool) {
		t.Helper()
		open := !want
		for deadline := time.Now().Add(timeout); open != want && time.Now().Before(deadline); {
			rc, _ := guest.run("nc -w 3 "+serverIP.Address+" 22 </dev/null 2>/dev/null | grep -q SSH", 15*time.Second)
			open = rc == 0
		}
		if open != want {
			t.Fatalf("%s: ssh to the floating ip open=%v, want %v", when, open, want)
		}
		t.Logf("%s: ssh open=%v", when, open)
	}
	if rc, out := guest.run("ping -c 2 -W 3 8.8.8.8", 20*time.Second); rc != 0 {
		t.Errorf("a vm with a floating ip must reach the internet: %s", out)
	}
	if rc, out := guest.run("nslookup -type=a cirros-cloud.net", 30*time.Second); rc != 0 {
		t.Errorf("a vm with a floating ip must resolve names: %s", out)
	}
	e.expectClosed(t, guest, "with a floating ip")
	e.touchSubnet(t, guest, "fjord-subnet-"+client.network+"-a", 5)
	e.expectClosed(t, guest, "after changes of the subnet")
	// The VM decides where its frames go. OVN handles those to a group address apart.
	if rc, out := guest.run(`IF=$(ip route | awk '/^default/ {print $5}'); GW=$(ip route | awk '/^default/ {print $3}'); MAC=$(ip neigh show $GW | awk '{for (i = 1; i < NF; i++) if ($i == "lladdr") print $(i + 1)}'); test -n "$MAC"`, 10*time.Second); rc != 0 {
		t.Errorf("the gateway's mac: %s", out)
	} else {
		for _, mac := range []string{"ff:ff:ff:ff:ff:ff", "01:00:5e:00:00:01"} {
			if rc, out := guest.run("sudo arp -i $IF -s $GW "+mac+" && ip neigh show $GW | grep -qi "+mac, 10*time.Second); rc != 0 {
				t.Errorf("send to %s: %s", mac, out)
				continue
			}
			e.expectClosed(t, guest, "sending to "+mac)
			if rc, out := guest.run("ip neigh show $GW | grep -qi "+mac, 10*time.Second); rc != 0 {
				t.Errorf("the tries did not all go to %s: %s", mac, out)
			}
		}
		if rc, out := guest.run("sudo arp -i $IF -s $GW $MAC && ip neigh show $GW | grep -qi $MAC", 10*time.Second); rc != 0 {
			t.Fatalf("send to the gateway again: %s", out)
		}
	}
	expectSSH(20*time.Second, "default group", false)

	var groups struct {
		Data []groupView `json:"data"`
	}
	e.mustCall(t, http.MethodGet, base+"/security-groups?networkId="+server.network, nil, http.StatusOK, &groups)
	rules := base + "/security-groups/" + groups.Data[0].ID + "/rules"
	// Only the client's own floating IP is let in, so this also shows that the server sees the real source.
	e.mustCall(t, http.MethodPost, rules, newRule(map[string]any{"direction": "inbound", "protocol": "tcp", "portMin": 22, "portMax": 22, "remoteCidr": clientIP.Address + "/32"}), http.StatusCreated, nil)
	expectSSH(4*time.Minute, "the client's floating ip allowed", true)

	// Another public subnet rewrites the VPC's routes.
	e.mustCall(t, http.MethodPost, base+"/networks/"+server.network+"/subnets", map[string]string{"name": "b", "cidr": fmt.Sprintf("10.%d.2.0/24", octet+1), "type": "public"}, http.StatusCreated, nil)
	time.Sleep(5 * time.Second)
	expectSSH(30*time.Second, "after adding a public subnet", true)

	e.mustCall(t, http.MethodDelete, base+"/floating-ips/"+serverIP.ID+"/target", nil, http.StatusOK, nil)
	expectSSH(30*time.Second, "detached", false)
	attach(serverIP, server.vm)
	expectSSH(time.Minute, "attached again", true)

	// A client with a private address of its own, not a floating IP: the VM's answers go into a refused range.
	e.mustCall(t, http.MethodPost, rules, newRule(map[string]any{"direction": "inbound", "protocol": "tcp", "portMin": 22, "portMax": 22, "remoteCidr": "0.0.0.0/0"}), http.StatusCreated, nil)
	e.expectOpenFromNodes(t, serverIP.Address, 22)

	// Deleting a VM leaves its floating IP to the project and nothing in the cluster.
	guest.conn.Close()
	e.deleteVM(t, "platform", server.vm)
	if f := get(serverIP.ID); f.Status != "Available" || f.Target != nil {
		t.Errorf("after the vm is gone: %+v", f)
	}
	e.mustCall(t, http.MethodDelete, base+"/floating-ips/"+clientIP.ID+"/target", nil, http.StatusOK, nil)
	eventually(t, time.Minute, "gateways, eips and rules to be gone", func() (bool, string) {
		var left []string
		for name := range ourObjects() {
			if !before[name] {
				left = append(left, name)
			}
		}
		return len(left) == 0, strings.Join(left, " ")
	})
}
