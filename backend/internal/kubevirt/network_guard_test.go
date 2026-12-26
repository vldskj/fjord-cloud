package kubevirt

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func withNetworkGuard(p *NetworkProvisioner, vpcs ...domain.VPCRanges) *NetworkProvisioner {
	p.UseNetworkGuard(func(context.Context) ([]domain.VPCRanges, error) { return vpcs, nil })
	return p
}

func TestPrefixesWithout(t *testing.T) {
	for name, x := range map[string]struct{ blocked, open, want []string }{
		"nothing open":          {[]string{"10.0.0.0/8"}, nil, []string{"10.0.0.0/8"}},
		"open elsewhere":        {[]string{"10.0.0.0/8"}, []string{"192.168.1.0/24"}, []string{"10.0.0.0/8"}},
		"all open":              {[]string{"10.1.0.0/16"}, []string{"10.0.0.0/8"}, nil},
		"one address":           {[]string{"10.0.0.0/30"}, []string{"10.0.0.1/32"}, []string{"10.0.0.0/32", "10.0.0.2/31"}},
		"ranges in one another": {[]string{"10.244.0.0/16", "10.0.0.0/8", "10.0.0.0/8"}, []string{"10.128.0.0/9"}, []string{"10.0.0.0/9"}},
		"in order":              {[]string{"192.168.0.0/16", "10.0.0.0/8"}, nil, []string{"10.0.0.0/8", "192.168.0.0/16"}},
	} {
		if got := prefixesWithout(x.blocked, x.open); !slices.Equal(got, x.want) {
			t.Errorf("%s: %v, want %v", name, got, x.want)
		}
	}
	// Every address is judged as it is by the ranges themselves.
	blocked, open := []string{"10.0.0.0/8", "172.16.0.0/12"}, []string{"10.1.0.0/16", "172.31.50.100/30", "172.31.0.2"}
	in := func(list []string, address string) bool {
		return slices.ContainsFunc(list, func(s string) bool {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				p = netip.PrefixFrom(netip.MustParseAddr(s), 32)
			}
			return p.Contains(netip.MustParseAddr(address))
		})
	}
	rest := prefixesWithout(blocked, open)
	for _, a := range []string{"10.0.255.255", "10.1.0.0", "10.1.255.255", "10.2.0.0", "172.31.50.99", "172.31.50.100", "172.31.50.103", "172.31.50.104", "172.31.0.1", "172.31.0.2", "172.31.0.3", "172.15.255.255", "172.32.0.0", "8.8.8.8"} {
		if got, want := in(rest, a), in(blocked, a) && !in(open, a); got != want {
			t.Errorf("%s: blocked %v, want %v", a, got, want)
		}
	}
}

func TestNetworkGuardGroups(t *testing.T) {
	p := withNetworkGuard(guardedProvisioner(nil))
	drop := p.networkGuardDrop(domain.VPCRanges{ID: "platform-web", CIDRs: []string{"10.1.0.0/16"}})
	if name := names([]map[string]any{drop})[0]; name != "SecurityGroup/fjord-guard-platform-web" {
		t.Errorf("name %s", name)
	}
	if manager := drop["metadata"].(map[string]any)["labels"].(map[string]any)[managedByLabel]; manager != "fjord-guard" || strings.Contains(securityGroupSelector, "guard") {
		t.Errorf("manager %v: a version from before the guard deletes the groups it does not know", manager)
	}
	spec := drop["spec"].(map[string]any)
	if in := spec["ingressRules"].([]any); len(in) != 0 {
		t.Errorf("inbound rules %v", in)
	}
	var toDNS, toRanges []string
	for _, r := range spec["egressRules"].([]any) {
		r := r.(map[string]any)
		if r["policy"] != "drop" || r["priority"] != int64(1) || r["ipVersion"] != "ipv4" || r["remoteType"] != "address" {
			t.Errorf("rule %v", r)
		}
		if r["remoteAddress"] == "172.31.0.2/32" {
			line := r["protocol"].(string)
			if r["portRangeMin"] != nil {
				line += " " + itoa(r["portRangeMin"]) + " " + itoa(r["portRangeMax"])
			}
			toDNS = append(toDNS, line)
		} else {
			toRanges = append(toRanges, r["remoteAddress"].(string))
		}
	}
	if want := []string{"tcp 1 52", "tcp 54 65535", "udp 1 52", "udp 54 65535", "icmp"}; !slices.Equal(toDNS, want) {
		t.Errorf("to the dns server %q, want %q", toDNS, want)
	}
	if want := prefixesWithout([]string{"10.0.0.0/8", "172.16.0.0/12"}, []string{"10.1.0.0/16", "172.31.50.100/30", "172.31.0.2"}); !slices.Equal(toRanges, want) {
		t.Errorf("ranges %q, want %q", toRanges, want)
	}
	if !reflect.DeepEqual(drop, p.networkGuardDrop(domain.VPCRanges{ID: "platform-web", CIDRs: []string{"10.1.0.0/16"}})) {
		t.Error("not the same twice, so kube-ovn would write it again")
	}

	// What users' groups allow comes after what the guard drops, and what opens a port without groups comes last.
	group := BuildSecurityGroupResource(domain.SecurityGroupDetail{Rules: []domain.SecurityGroupRule{{Direction: "outbound", Protocol: "all", RemoteCIDR: ptr("0.0.0.0/0")}}})
	priority := func(resource map[string]any, rules string) int64 {
		return resource["spec"].(map[string]any)[rules].([]any)[0].(map[string]any)["priority"].(int64)
	}
	open := networkGuardOpen()
	if a, b, c := priority(drop, "egressRules"), priority(group, "egressRules"), priority(open, "egressRules"); a >= b || b >= c || priority(open, "ingressRules") != c {
		t.Errorf("priorities %d %d %d", a, b, c)
	}
}

func itoa(v any) string { return strconv.FormatInt(v.(int64), 10) }

func TestAttachedGroups(t *testing.T) {
	subnet := domain.Subnet{NetworkID: "platform-web", NADName: "nad"}
	web := []domain.SecurityGroupRef{{OVNName: "fjord-sg-web"}}
	for name, x := range map[string]struct {
		groups []domain.SecurityGroupRef
		guard  bool
		want   any
		secure any
	}{
		"groups":              {web, true, "fjord-sg-web,fjord-guard-platform-web", "true"},
		"no groups":           {nil, true, "fjord-guard-platform-web,fjord-guard-open", nil},
		"groups, no guard":    {web, false, "fjord-sg-web", "true"},
		"no groups, no guard": {nil, false, nil, nil},
	} {
		got := securityGroupAnnotations("ns", subnet, x.groups, x.guard)["annotations"].(map[string]any)
		if got["nad.ns.ovn.kubernetes.io/security_groups"] != x.want || got["nad.ns.ovn.kubernetes.io/port_security"] != x.secure {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestSyncNetworkGuards(t *testing.T) {
	web, db := domain.VPCRanges{ID: "platform-web", CIDRs: []string{"10.1.0.0/16"}}, domain.VPCRanges{ID: "platform-db", CIDRs: []string{"10.2.0.0/16"}}
	applier := &recordingApplier{}
	p := withNetworkGuard(guardedProvisioner(applier), web, db)
	applier.groupSpecs = map[string]map[string]any{
		"fjord-guard-platform-web":  p.networkGuardDrop(web)["spec"].(map[string]any),
		"fjord-guard-platform-gone": {},
		"fjord-sg-1":                {},
	}
	if err := p.SyncNetworkGuards(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"apply SecurityGroup/fjord-guard-open", "apply SecurityGroup/fjord-guard-platform-db", "delete SecurityGroup/fjord-guard-platform-gone"}
	if !slices.Equal(applier.calls, want) {
		t.Errorf("calls %q, want %q", applier.calls, want)
	}

	down := errors.New("down")
	p.UseNetworkGuard(func(context.Context) ([]domain.VPCRanges, error) { return nil, down })
	applier.calls = nil
	if err := p.SyncNetworkGuards(context.Background()); !errors.Is(err, down) || len(applier.calls) != 0 {
		t.Errorf("without the database: %v, calls %q", err, applier.calls)
	}
	if err := NewNetworkProvisioner("ns", "", applier).SyncNetworkGuards(context.Background()); err != nil || len(applier.calls) != 0 {
		t.Errorf("without a guard: %v, calls %q", err, applier.calls)
	}
}

func TestVPCComesAndGoesWithItsGuard(t *testing.T) {
	applier := &recordingApplier{}
	p := withNetworkGuard(guardedProvisioner(applier))
	network := domain.Network{ID: "platform-web", CIDR: "10.1.0.0/16", OVNVPCName: "fjord-vpc-platform-web"}
	if err := p.CreateNetwork(context.Background(), network); err != nil {
		t.Fatal(err)
	}
	if want := []string{"apply SecurityGroup/fjord-guard-platform-web", "apply Vpc/fjord-vpc-platform-web"}; !slices.Equal(applier.calls, want) {
		t.Errorf("made %q", applier.calls)
	}
	applier.calls = nil
	if err := p.DeleteNetwork(context.Background(), network); err != nil {
		t.Fatal(err)
	}
	if n := len(applier.calls); n < 2 || applier.calls[n-2] != "delete Vpc/fjord-vpc-platform-web" || applier.calls[n-1] != "delete SecurityGroup/fjord-guard-platform-web" {
		t.Errorf("deleted %q", applier.calls)
	}
}

func TestDriftOfTheNetworkGuard(t *testing.T) {
	subnet := domain.Subnet{NetworkID: "platform-web", NADName: "nad"}
	on := func(groups, secure string) []map[string]string {
		m := map[string]string{"nad.ns.ovn.kubernetes.io/security_groups": groups}
		if secure != "" {
			m["nad.ns.ovn.kubernetes.io/port_security"] = secure
		}
		return []map[string]string{m}
	}
	applier := &recordingApplier{
		groupSpecs: map[string]map[string]any{"fjord-guard-open": {}},
		vmAnnotations: map[string][]map[string]string{
			"guarded": on("web,fjord-guard-platform-web", "true"), "from-before": on("web", "true"),
			"worker": on("fjord-guard-open,fjord-guard-platform-web", ""), "bare-worker": {nil},
			"closed-worker": on("fjord-guard-platform-web", ""),
		},
	}
	var vms []domain.VMSecurityGroups
	for _, id := range []string{"guarded", "from-before"} {
		vms = append(vms, domain.VMSecurityGroups{VM: domain.VirtualMachine{ID: id}, Subnet: subnet, Groups: []domain.SecurityGroupRef{{OVNName: "web"}}})
	}
	for _, id := range []string{"worker", "bare-worker", "closed-worker"} {
		vms = append(vms, domain.VMSecurityGroups{VM: domain.VirtualMachine{ID: id}, Subnet: subnet})
	}
	p := withNetworkGuard(guardedProvisioner(applier))
	p.namespace = "ns"
	drift, err := p.SecurityGroupDrift(context.Background(), nil, vms)
	if want := map[string]bool{"from-before": true, "bare-worker": true, "closed-worker": true}; err != nil || !reflect.DeepEqual(drift.VMs, want) {
		t.Errorf("drift %v %v, want %v", drift.VMs, err, want)
	}
	// With nothing that opens it, the guard alone would cut a port without groups off.
	applier.groupSpecs = nil
	drift, err = p.SecurityGroupDrift(context.Background(), nil, vms)
	if want := map[string]bool{"from-before": true}; err != nil || !reflect.DeepEqual(drift.VMs, want) {
		t.Errorf("without the open group: %v %v, want %v", drift.VMs, err, want)
	}
}

func TestGroupsOfWorkerPods(t *testing.T) {
	applier := &recordingApplier{}
	p := withNetworkGuard(guardedProvisioner(applier))
	subnet := domain.Subnet{NetworkID: "platform-web", NADName: "nad"}
	if err := p.SetVirtualMachineSecurityGroups(context.Background(), domain.VirtualMachine{ID: "w-1"}, subnet, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(applier.calls, "patch pods fjord-cloud.io/worker-id=w-1") || !slices.Contains(applier.calls, "patch pods fjord-cloud.io/vm-id=w-1") {
		t.Errorf("calls %q", applier.calls)
	}
}

// A changed pod template would restart every load balancer once, and cut its connections.
func TestLoadBalancerPodsAreGuardedInPlace(t *testing.T) {
	lb, subnet := testLoadBalancer(), lbSubnet("private")
	subnet.NetworkID = "platform-web"
	plain, guarded := &recordingApplier{}, &recordingApplier{}
	if err := lbProvisioner(plain).ApplyLoadBalancer(context.Background(), lb, subnet, "vpc"); err != nil {
		t.Fatal(err)
	}
	p := withNetworkGuard(lbProvisioner(guarded))
	p.UseSubnetGuard([]string{"10.0.0.0/8"}, nil, nil, nil)
	if err := p.ApplyLoadBalancer(context.Background(), lb, subnet, "vpc"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain.resources, guarded.resources) {
		t.Error("the guard changes the load balancer's objects")
	}
	annotations := guarded.patchedPods[0].patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	if got := annotations[nadProvider(lbProvisioner(plain).namespace, subnet)+".kubernetes.io/security_groups"]; got != lb.OVNName+",fjord-guard-platform-web" {
		t.Errorf("pod annotations %v", annotations)
	}
}

// What starts with the guard, and what is read back from the cluster to see that it is there.
func TestGuardOnNewPortsAndReadBack(t *testing.T) {
	ctx := context.Background()
	subnet := domain.Subnet{NetworkID: "platform-web", NADName: "nad"}
	const key = "nad.ns.ovn.kubernetes.io/security_groups"
	worker := buildKubernetesWorker("ns", "fast", "image", KubernetesWorker{ID: "w-1", Subnet: subnet}, "", true).VirtualMachine
	template := worker["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
	if template[key] != "fjord-guard-platform-web,fjord-guard-open" {
		t.Errorf("worker %v", template)
	}
	if _, set := template["nad.ns.ovn.kubernetes.io/port_security"]; set {
		t.Errorf("a worker's pods send with addresses of their own: %v", template)
	}

	cluster := newContainerCluster(ContainerConfig{Namespace: "ctr", NetworkNamespace: "ns", NetworkGuard: true}, nil)
	pod := cluster.buildPod(domain.Container{SecurityGroups: []domain.SecurityGroupRef{{OVNName: "web"}}}, subnet, false)
	if pod.Annotations[key] != "web,fjord-guard-platform-web" {
		t.Errorf("container %v", pod.Annotations)
	}
	if got := cluster.containerPod(pod); !got.Guarded || !slices.Equal(got.SecurityGroups, []string{"web"}) {
		t.Errorf("read back %+v", got)
	}
	pod.Annotations[key] = "web"
	if got := cluster.containerPod(pod); got.Guarded || !slices.Equal(got.SecurityGroups, []string{"web"}) {
		t.Errorf("without the guard %+v", got)
	}

	object := func(resource map[string]any, namespace string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: resource}
		o.SetNamespace(namespace)
		return o
	}
	launcher := object(map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "virt-launcher-w-1",
		"labels": map[string]any{workerIDLabel: "w-1"}, "annotations": map[string]any{key: "of the pod"}}}, "ns")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ovnSecurityGroups: "SecurityGroupList", kubernetesWorkerVMs: "VirtualMachineList", vmInstances: "VirtualMachineInstanceList", corePods: "PodList",
	}, object(worker, "ns"), launcher)
	applier := &DynamicApplier{client: client}
	if got, err := applier.VMAnnotations(ctx, "ns"); err != nil || len(got["w-1"]) != 2 || got["w-1"][1][key] != "of the pod" {
		t.Errorf("a worker's annotations %v %v", got, err)
	}
	if _, err := client.Resource(ovnSecurityGroups).Create(ctx, object(networkGuardOpen(), ""), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if specs, err := applier.SecurityGroupSpecs(ctx); err != nil || !sameGroup(specs[networkGuardOpenGroup], networkGuardOpen()) {
		t.Errorf("specs %v %v", specs, err)
	}
	if listed, err := applier.ListSecurityGroups(ctx); err != nil || len(listed) != 0 {
		t.Errorf("SyncSecurityGroups would delete %v, %v", listed, err)
	}
}
