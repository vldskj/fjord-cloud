package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func hostsClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		clusterNodes: "NodeList", leases: "LeaseList", corePods: "PodList", vmInstances: "VirtualMachineInstanceList", virtualMachines: "VirtualMachineList",
	}, objects...)
}

func parsed(t *testing.T, text string) *unstructured.Unstructured {
	t.Helper()
	object := &unstructured.Unstructured{}
	if err := object.UnmarshalJSON([]byte(text)); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return object
}

type testNode struct {
	name, labels, kvm, conditions string
	cordoned                      bool
	taints                        string
}

func (n testNode) object(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	if n.conditions == "" {
		n.conditions = `{"type":"Ready","status":"True"}`
	}
	return parsed(t, fmt.Sprintf(`{"apiVersion":"v1","kind":"Node","metadata":{"name":%q,"labels":{%s}},"spec":{"unschedulable":%v,"taints":[%s]},
"status":{"capacity":{"cpu":"16","memory":"32Gi"},"allocatable":{"cpu":"16","memory":"30Gi","devices.kubevirt.io/kvm":%q},"conditions":[%s],
"addresses":[{"type":"InternalIP","address":"10.0.0.9"},{"type":"Hostname","address":%q}],"nodeInfo":{"osImage":"Rocky","kubeletVersion":"v1.37.2"}}}`,
		n.name, n.labels, n.cordoned, n.taints, n.kvm, n.conditions, n.name))
}

func leaseOf(t *testing.T, node string, ago time.Duration) *unstructured.Unstructured {
	t.Helper()
	return parsed(t, fmt.Sprintf(`{"apiVersion":"coordination.k8s.io/v1","kind":"Lease","metadata":{"name":%q,"namespace":"kube-node-lease"},
"spec":{"leaseDurationSeconds":40,"renewTime":%q}}`, node, time.Now().Add(-ago).UTC().Format("2006-01-02T15:04:05.000000Z")))
}

const canRunVMs = `"kubevirt.io/schedulable":"true"`

func TestHostStatus(t *testing.T) {
	ready := `{"type":"Ready","status":"True"}`
	for _, c := range []struct {
		name        string
		node        testNode
		lease       time.Duration // ago; 0 is no lease
		status, why string
	}{
		{"works", testNode{labels: canRunVMs, kvm: "1k"}, 5 * time.Second, "Ready", ""},
		{"went off and is still said to be ready", testNode{labels: canRunVMs, kvm: "1k"}, 45 * time.Second, "NoAnswer", "NoAnswer"},
		{"no lease", testNode{labels: canRunVMs, kvm: "1k"}, 0, "Ready", ""},
		{"off", testNode{labels: canRunVMs, kvm: "1k", conditions: `{"type":"Ready","status":"Unknown"}`}, time.Hour, "NoAnswer", "NoAnswer"},
		{"no conditions yet", testNode{labels: canRunVMs, kvm: "1k", conditions: `{"type":"Other","status":"True"}`}, time.Second, "NoAnswer", "NoAnswer"},
		{"answers but does not work", testNode{labels: canRunVMs, kvm: "1k", conditions: `{"type":"Ready","status":"False"}`}, time.Second, "NotReady", "NotReady"},
		{"cordoned", testNode{labels: canRunVMs, kvm: "1k", cordoned: true}, time.Second, "Ready", "Cordoned"},
		{"control plane", testNode{labels: `"node-role.kubernetes.io/control-plane":""`, kvm: "0"}, time.Second, "Ready", "ControlPlane"},
		{"control plane that runs VMs", testNode{labels: canRunVMs + `,"node-role.kubernetes.io/control-plane":""`, kvm: "1k"}, time.Second, "Ready", ""},
		{"without KubeVirt", testNode{labels: `"kubevirt.io/schedulable":"false"`, kvm: "0"}, time.Second, "Ready", "NotVirtualized"},
		{"without KVM, though KubeVirt says it can", testNode{labels: canRunVMs, kvm: "0"}, time.Second, "Ready", "NoKVM"},
		{"out of memory", testNode{labels: canRunVMs, kvm: "1k", conditions: ready + `,{"type":"MemoryPressure","status":"True"}`}, time.Second, "Ready", "MemoryPressure"},
		{"out of disk", testNode{labels: canRunVMs, kvm: "1k", conditions: ready + `,{"type":"DiskPressure","status":"True"}`}, time.Second, "Ready", "DiskPressure"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.node.name = "a"
			objects := []runtime.Object{c.node.object(t)}
			if c.lease > 0 {
				objects = append(objects, leaseOf(t, "a", c.lease))
			}
			hosts, err := NewStatusReader("fjord-vms", "fast", hostsClient(objects...)).Hosts(t.Context())
			if err != nil || len(hosts) != 1 {
				t.Fatalf("%v %v", hosts, err)
			}
			h := hosts[0]
			if h.Status != c.status || h.WhyNoVMs != c.why || h.RunsVMs() != (c.why == "") {
				t.Errorf("got %s %q, want %s %q", h.Status, h.WhyNoVMs, c.status, c.why)
			}
			if h.Cores != 16 || h.MemoryBytes != 30<<30 || h.OS != "Rocky" || (c.lease > 0) != (h.HeardAt != nil) {
				t.Errorf("%+v", h)
			}
		})
	}
}

// A node whose clock is wrong renews its lease all the same.
func TestHostWithAWrongClock(t *testing.T) {
	var w leaseWatch
	now := time.Now()
	const holds = 40 * time.Second
	for _, clock := range []time.Duration{-time.Hour, time.Hour} {
		node := fmt.Sprint(clock)
		w.heard(node, now.Add(clock), holds, now)
		for i := 1; i <= 3; i++ {
			at := now.Add(time.Duration(i) * 10 * time.Second)
			if heard := w.heard(node, at.Add(clock), holds, at); !heard.Equal(at) {
				t.Errorf("clock %s, look %d: heard %s before", clock, i, at.Sub(heard))
			}
		}
		last := now.Add(30 * time.Second)
		if heard := w.heard(node, last.Add(clock), holds, now.Add(5*time.Minute)); !heard.Equal(last) {
			t.Errorf("clock %s: not renewed, but heard at %s, not %s", clock, heard, last)
		}
	}
	// Nobody looked for an hour, and it was renewed 50 minutes ago.
	w.heard("a", now, holds, now)
	if heard := w.heard("a", now.Add(10*time.Minute), holds, now.Add(time.Hour)); !heard.Equal(now.Add(10 * time.Minute)) {
		t.Errorf("heard at %s", heard)
	}
}

// The API's own loop looks often enough that a clock that is slow does not matter to who looks once.
func TestHostWithASlowClockAnswers(t *testing.T) {
	client := hostsClient(testNode{name: "slow", labels: canRunVMs, kvm: "1k"}.object(t), leaseOf(t, "slow", 65*time.Second))
	r := NewStatusReader("fjord-vms", "fast", client)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.WatchHosts(ctx)
	if err := client.Tracker().Update(leases, leaseOf(t, "slow", 55*time.Second), nodeLeaseNamespace); err != nil {
		t.Fatal(err)
	}
	r.WatchHosts(ctx)
	hosts, err := r.Hosts(t.Context())
	if err != nil || hosts[0].Status != domain.HostReady || !hosts[0].RunsVMs() {
		t.Errorf("%+v %v", hosts, err)
	}
	if hostsEvery >= nodeLeaseFor {
		t.Errorf("a lease of %s is looked at every %s", nodeLeaseFor, hostsEvery)
	}
}

func TestHostWithATaint(t *testing.T) {
	for taints, want := range map[string]string{
		`{"key":"gpu","effect":"NoSchedule"}`:                                        domain.HostTainted,
		`{"key":"gpu","effect":"PreferNoSchedule"},{"key":"x","effect":"NoExecute"}`: domain.HostTainted,
		`{"key":"gpu","effect":"PreferNoSchedule"}`:                                  "",
		`{"key":"node-role.kubernetes.io/control-plane","effect":"NoSchedule"}`:      domain.HostControlPlane,
	} {
		r := NewStatusReader("fjord-vms", "fast", hostsClient(testNode{name: "a", labels: canRunVMs, kvm: "1k", taints: taints}.object(t), leaseOf(t, "a", time.Second)))
		if hosts, err := r.Hosts(t.Context()); err != nil || hosts[0].WhyNoVMs != want {
			t.Errorf("%s: %+v %v", taints, hosts, err)
		}
	}
}

func hostPod(t *testing.T, namespace, name, node, phase, cpu, memory string) *unstructured.Unstructured {
	t.Helper()
	return parsed(t, fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":%q,"namespace":%q},"spec":{"nodeName":%q,"containers":[{"name":"c","resources":{"requests":{"cpu":%q,"memory":%q}}}]},"status":{"phase":%q}}`,
		name, namespace, node, cpu, memory, phase))
}

func hostVMI(t *testing.T, name, node, phase string) *unstructured.Unstructured {
	t.Helper()
	return parsed(t, fmt.Sprintf(`{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineInstance","metadata":{"name":%q,"namespace":"fjord-vms","labels":{"fjord-cloud.io/project":"data"}},
"spec":{"domain":{"cpu":{"cores":2},"memory":{"guest":"2Gi"}}},"status":{"phase":%q,"nodeName":%q}}`, name, phase, node))
}

func TestHostLoad(t *testing.T) {
	movable := hostVMI(t, "one", "a", "Running")
	if err := unstructured.SetNestedSlice(movable.Object, []any{map[string]any{"type": "LiveMigratable", "status": "True"}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	client := hostsClient(
		testNode{name: "a", labels: canRunVMs, kvm: "1k"}.object(t), testNode{name: "b", labels: canRunVMs, kvm: "1k", cordoned: true}.object(t),
		leaseOf(t, "a", time.Second), leaseOf(t, "b", time.Second),
		movable, hostVMI(t, "two", "a", "Running"), hostVMI(t, "ended", "a", "Succeeded"), hostVMI(t, "waits", "", "Pending"),
		hostPod(t, "fjord-vms", "launcher-one", "a", "Running", "200m", "2300Mi"), hostPod(t, "fjord-vms", "launcher-two", "a", "Running", "200m", "2300Mi"),
		hostPod(t, "fjord-vms", "launcher-ended", "a", "Succeeded", "200m", "2300Mi"), hostPod(t, "fjord-vms", "launcher-waits", "", "Pending", "200m", "2300Mi"),
		hostPod(t, "fjord-containers", "web", "a", "Running", "250m", "512Mi"), hostPod(t, "fjord-containers", "db", "a", "Running", "250m", "168Mi"),
		hostPod(t, "fjord-kubernetes", "control-plane", "a", "Running", "750m", "344Mi"), hostPod(t, "other", "not-ours", "a", "Running", "4", "8Gi"),
	)
	r := NewStatusReader("fjord-vms", "fast", client)
	r.UsePodsIn("fjord-containers", "fjord-kubernetes")
	hosts, err := r.Hosts(t.Context())
	if err != nil || len(hosts) != 2 {
		t.Fatalf("%v %v", hosts, err)
	}
	given := int64(2*2300+1024) << 20
	if want := (domain.HostLoad{VMs: 2, VCPUs: 6, MemoryBytes: given}); *hosts[0].Load != want {
		t.Errorf("got %+v, want %+v", *hosts[0].Load, want)
	}
	if want := int64(30<<30) - given - domain.HostSystemMemory; hosts[0].FreeMemory() != want {
		t.Errorf("free %d, want %d", hosts[0].FreeMemory(), want)
	}
	if hosts[1].FreeMemory() != 0 || *hosts[1].Load != (domain.HostLoad{}) {
		t.Errorf("the cordoned one: free %d, %+v", hosts[1].FreeMemory(), hosts[1].Load)
	}

	vms, err := r.HostVMs(t.Context(), "a")
	if err != nil || len(vms) != 2 || vms[0] != (domain.HostVM{ID: "one", Name: "one", ProjectID: "data", Status: "Running", VCPUs: 2, MemoryBytes: 2 << 30, Movable: true}) || vms[1].Movable {
		t.Errorf("%+v %v", vms, err)
	}

	// What is given out is unknown, not nothing, when the pods cannot be listed.
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	if hosts, err = r.Hosts(t.Context()); err != nil || hosts[0].Load != nil || hosts[0].FreeMemory() != 0 || !hosts[0].RunsVMs() {
		t.Errorf("without pods: %+v %v", hosts, err)
	}
	client.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	if hosts, err = r.Hosts(t.Context()); err == nil {
		t.Errorf("without nodes: %+v", hosts)
	}
}

func TestPodRequest(t *testing.T) {
	container := func(memory string) corev1.Container {
		return corev1.Container{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"memory": resource.MustParse(memory)}}}
	}
	stays := func(memory string) corev1.Container {
		c, always := container(memory), corev1.ContainerRestartPolicyAlways
		c.RestartPolicy = &always
		return c
	}
	for _, c := range []struct {
		name     string
		init     []corev1.Container
		main     []corev1.Container
		overhead string
		want     string
	}{
		{"adds up", nil, []corev1.Container{container("1Gi"), container("2Gi")}, "0", "3Gi"},
		{"a small one before", []corev1.Container{container("1Gi")}, []corev1.Container{container("2Gi")}, "0", "2Gi"},
		{"a large one before", []corev1.Container{container("5Gi")}, []corev1.Container{container("2Gi")}, "0", "5Gi"},
		{"one that stays", []corev1.Container{stays("1Gi"), container("5Gi")}, []corev1.Container{container("2Gi")}, "0", "6Gi"},
		{"overhead", nil, []corev1.Container{container("1Gi")}, "160Mi", "1184Mi"},
		{"nothing asked for", nil, []corev1.Container{{}}, "0", "0"},
	} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: c.init, Containers: c.main, Overhead: corev1.ResourceList{"memory": resource.MustParse(c.overhead)}}}
		if got, want := podRequest(pod, "memory").Value(), resource.MustParse(c.want); got != want.Value() {
			t.Errorf("%s: %d, want %s", c.name, got, c.want)
		}
	}
}

func TestStorageSharesAreRemembered(t *testing.T) {
	class := func(server string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "storage.k8s.io/v1", "kind": "StorageClass",
			"metadata": map[string]any{"name": "fast"}, "parameters": map[string]any{"server": server, "share": "/disks"}}}
	}
	classes := schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}
	client := hostsClient(class("nas-1"))
	r := NewStatusReader("fjord-vms", "fast", client)
	if shares, known := r.StorageShares(); known || len(shares) != 0 {
		t.Errorf("before a look: %v %v", shares, known)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.WatchHosts(ctx) // looks once
	r.WatchHosts(ctx)
	if err := client.Tracker().Update(classes, class("nas-2"), ""); err != nil {
		t.Fatal(err)
	}
	r.WatchHosts(ctx)
	if err := client.Tracker().Delete(classes, "", "fast"); err != nil {
		t.Fatal(err)
	}
	r.WatchHosts(ctx) // cannot read it any more
	if shares, known := r.StorageShares(); !known || !slices.Equal(shares, []domain.StorageShare{{Server: "nas-1", Share: "/disks"}, {Server: "nas-2", Share: "/disks"}}) {
		t.Errorf("%v", shares)
	}
}

// No storage class, or one without a server, has nothing to hide. One that could not be read may have.
func TestStorageSharesOfNoServer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, c := range map[string]struct {
		class string
		err   error
		known bool
	}{
		"none set":       {class: "", known: true},
		"not there":      {class: "fast", known: true},
		"could not read": {class: "fast", err: errors.New("no")},
	} {
		client := hostsClient()
		client.PrependReactor("get", "storageclasses", func(clienttesting.Action) (bool, runtime.Object, error) { return c.err != nil, nil, c.err })
		r := NewStatusReader("fjord-vms", c.class, client)
		r.WatchHosts(ctx)
		if shares, known := r.StorageShares(); known != c.known || len(shares) != 0 {
			t.Errorf("%s: %v %v", name, shares, known)
		}
	}
}

func TestHostNamesAreRemembered(t *testing.T) {
	client := hostsClient(testNode{name: "a"}.object(t), testNode{name: "b"}.object(t))
	r := NewStatusReader("fjord-vms", "fast", client)
	if names, known := r.HostNames(); known || len(names) != 0 {
		t.Errorf("before a look: %v %v", names, known)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r.WatchHosts(ctx) // looks once
	if err := client.Resource(clusterNodes).Delete(t.Context(), "b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	r.WatchHosts(ctx)
	if names, known := r.HostNames(); !known || !slices.Equal(names, []string{"10.0.0.9", "a", "b"}) {
		t.Errorf("%v %v", names, known)
	}
	r.names.readAt = time.Now().Add(-time.Hour)
	if _, known := r.HostNames(); known {
		t.Error("known an hour later")
	}
}

func TestPreflightCountsHostsThatCanRunVMs(t *testing.T) {
	works, noKVM := testNode{name: "a", labels: canRunVMs, kvm: "1k"}, testNode{name: "b", labels: canRunVMs, kvm: "0"}
	for _, c := range []struct {
		name   string
		nodes  []testNode
		bAgo   time.Duration
		status string
		says   string
	}{
		{"one of two", []testNode{works, noKVM}, time.Second, "OK", "1 of 2"},
		{"none", []testNode{noKVM}, time.Second, "Failed", "0 of 1"},
		{"another is off", []testNode{works, noKVM}, time.Hour, "Warning", "not ready: b"},
	} {
		objects := []runtime.Object{leaseOf(t, "a", time.Second), leaseOf(t, "b", c.bAgo)}
		for _, n := range c.nodes {
			objects = append(objects, n.object(t))
		}
		hosts, err := NewStatusReader("fjord-vms", "fast", hostsClient(objects...)).hosts(t.Context())
		if check := hostCheck(hosts); err != nil || check.Status != c.status || !strings.Contains(check.Message, c.says) {
			t.Errorf("%s: %+v %v", c.name, check, err)
		}
	}
}
