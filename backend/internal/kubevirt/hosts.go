package kubevirt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	clusterNodes = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	leases       = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}
)

const (
	nodeLeaseNamespace = "kube-node-lease"
	// nodeLeaseFor is how long a node's lease holds when it does not say, which is what the kubelet asks for by default.
	nodeLeaseFor = 40 * time.Second

	schedulableLabel  = "kubevirt.io/schedulable"
	controlPlaneLabel = "node-role.kubernetes.io/control-plane"
	kvmDevice         = "devices.kubevirt.io/kvm"
)

// UsePodsIn names the namespaces of what else is given out on the hosts, for Hosts to count too: users' containers and
// the control planes of their Kubernetes clusters.
func (r *StatusReader) UsePodsIn(namespaces ...string) { r.podNamespaces = namespaces }

// leaseWatch knows when each node was last heard of. A node writes its own time in its lease, and its clock may be
// wrong, so a renewal that is seen to happen counts from when it is seen, as Kubernetes itself does.
type leaseWatch struct {
	mu    sync.Mutex
	nodes map[string]seenLease
}

type seenLease struct {
	renewed  time.Time // as the node says
	heard    time.Time // by our clock
	lookedAt time.Time
}

// heard notes a lease as read now, and returns when its node was last heard of.
func (w *leaseWatch) heard(node string, renewed time.Time, holds time.Duration, now time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	last, known := w.nodes[node]
	seen := seenLease{renewed: renewed, heard: renewed, lookedAt: now}
	switch {
	case known && last.renewed.Equal(renewed):
		seen.heard = last.heard
	case known && now.Sub(last.lookedAt) <= holds:
		seen.heard = now // it was renewed since the last look, which was just now
	case renewed.After(now):
		seen.heard = now
	}
	if w.nodes == nil {
		w.nodes = map[string]seenLease{}
	}
	w.nodes[node] = seen
	return seen.heard
}

// Hosts returns the cluster's nodes by name, with what VMs and containers have been given on them.
func (r *StatusReader) Hosts(ctx context.Context) ([]domain.Host, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("there is no cluster")
	}
	var hosts []domain.Host
	var hostsErr, loadErr error
	var loads map[string]domain.HostLoad
	together(
		func() { hosts, hostsErr = r.hosts(ctx) },
		func() { loads, loadErr = r.hostLoads(ctx) },
	)
	if hostsErr != nil {
		return nil, hostsErr
	}
	if loadErr != nil {
		log.Printf("read what is given out on the hosts: %v", loadErr)
		return hosts, nil
	}
	for i := range hosts {
		load := loads[hosts[i].Name]
		hosts[i].Load = &load
	}
	return hosts, nil
}

// hosts reads the nodes and how they are.
func (r *StatusReader) hosts(ctx context.Context) ([]domain.Host, error) {
	var nodes, renewals *unstructured.UnstructuredList
	var nodesErr, leasesErr error
	together(
		func() { nodes, nodesErr = r.client.Resource(clusterNodes).List(ctx, metav1.ListOptions{}) },
		func() {
			renewals, leasesErr = r.client.Resource(leases).Namespace(nodeLeaseNamespace).List(ctx, metav1.ListOptions{})
		},
	)
	if nodesErr != nil {
		return nil, fmt.Errorf("list nodes: %w", nodesErr)
	}
	r.names.saw(nodes.Items, time.Now())
	byNode := map[string]*unstructured.Unstructured{}
	if leasesErr != nil {
		// The nodes' own word is left, which is about a minute late.
		log.Printf("list node leases: %v", leasesErr)
	} else {
		for i := range renewals.Items {
			byNode[renewals.Items[i].GetName()] = &renewals.Items[i]
		}
	}
	now := time.Now()
	hosts := make([]domain.Host, 0, len(nodes.Items))
	for i := range nodes.Items {
		var node corev1.Node
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(nodes.Items[i].Object, &node); err != nil {
			return nil, fmt.Errorf("read node %s: %w", nodes.Items[i].GetName(), err)
		}
		hosts = append(hosts, r.host(&node, byNode[node.Name], now))
	}
	slices.SortFunc(hosts, func(a, b domain.Host) int { return cmp.Compare(a.Name, b.Name) })
	return hosts, nil
}

func (r *StatusReader) host(node *corev1.Node, lease *unstructured.Unstructured, now time.Time) domain.Host {
	host := domain.Host{
		Name: node.Name, Status: domain.HostNoAnswer, Cordoned: node.Spec.Unschedulable,
		Cores: node.Status.Capacity.Cpu().Value(), MemoryBytes: node.Status.Allocatable.Memory().Value(),
		OS: node.Status.NodeInfo.OSImage, Version: node.Status.NodeInfo.KubeletVersion, MemoryCapacity: node.Status.Capacity.Memory().Value(),
	}
	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP && host.Address == "" {
			host.Address = address.Address
		}
	}
	is := map[corev1.NodeConditionType]corev1.ConditionStatus{}
	for _, condition := range node.Status.Conditions {
		is[condition.Type] = condition.Status
		if condition.Type == corev1.NodeReady && !condition.LastHeartbeatTime.IsZero() {
			host.HeardAt = &condition.LastHeartbeatTime.Time
		}
	}
	switch is[corev1.NodeReady] {
	case corev1.ConditionTrue:
		host.Status = domain.HostReady
	case corev1.ConditionFalse:
		host.Status = domain.HostNotReady
	}
	// A node that went off is still Ready for about a minute; its lease runs out before.
	if renewed, holds, ok := leaseTimes(lease); ok {
		heard := r.leases.heard(node.Name, renewed, holds, now)
		host.HeardAt = &heard
		if now.Sub(heard) > holds {
			host.Status = domain.HostNoAnswer
		}
	}
	host.MemoryPressure = is[corev1.NodeMemoryPressure] == corev1.ConditionTrue
	host.DiskPressure = is[corev1.NodeDiskPressure] == corev1.ConditionTrue
	host.WhyNoVMs = whyNoVMs(node, host)
	return host
}

func leaseTimes(lease *unstructured.Unstructured) (renewed time.Time, holds time.Duration, ok bool) {
	if lease == nil {
		return time.Time{}, 0, false
	}
	at, _, _ := unstructured.NestedString(lease.Object, "spec", "renewTime")
	renewed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, 0, false
	}
	holds = nodeLeaseFor
	if seconds, _, _ := unstructured.NestedInt64(lease.Object, "spec", "leaseDurationSeconds"); seconds > 0 {
		holds = time.Duration(seconds) * time.Second
	}
	return renewed, holds, true
}

// whyNoVMs says why no VM can start on a node, or "". KubeVirt's label alone does not tell: a node whose processor has
// no hardware virtualization has it too, and then no KVM device to give a VM.
func whyNoVMs(node *corev1.Node, host domain.Host) string {
	_, controlPlane := node.Labels[controlPlaneLabel]
	kvm := node.Status.Allocatable[kvmDevice]
	switch {
	case host.Status != domain.HostReady:
		return host.Status
	case host.Cordoned:
		return domain.HostCordoned
	case node.Labels[schedulableLabel] != "true" && controlPlane:
		return domain.HostControlPlane
	case node.Labels[schedulableLabel] != "true":
		return domain.HostNotVirtualized
	case kvm.IsZero():
		return domain.HostNoKVM
	case host.MemoryPressure:
		return domain.HostMemoryPressure
	case host.DiskPressure:
		return domain.HostDiskPressure
	}
	// VMs tolerate no taint. Those the cluster sets by itself are among the reasons above.
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			if taint.Key == controlPlaneLabel {
				return domain.HostControlPlane
			}
			return domain.HostTainted
		}
	}
	return ""
}

// hostLoads adds up, by node, what the pods of VMs and containers have been given.
func (r *StatusReader) hostLoads(ctx context.Context) (map[string]domain.HostLoad, error) {
	namespaces := append([]string{r.namespace}, r.podNamespaces...)
	lists, errs := make([]*unstructured.UnstructuredList, len(namespaces)), make([]error, len(namespaces)+1)
	var instances *sharedList
	reads := []func(){func() { instances, errs[len(namespaces)] = r.list(ctx, sharedListKey{resource: vmInstances}) }}
	for i, namespace := range namespaces {
		reads = append(reads, func() {
			lists[i], errs[i] = r.client.Resource(corePods).Namespace(namespace).List(ctx, metav1.ListOptions{})
		})
	}
	together(reads...)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	loads, milliCPUs := map[string]domain.HostLoad{}, map[string]int64{}
	for i := range instances.items {
		vmi := &instances.items[i]
		if node := statusField(vmi, "nodeName"); node != "" && !instanceEnded(vmi) {
			load := loads[node]
			load.VMs++
			load.VCPUs += int64(vcpus(vmi))
			loads[node] = load
		}
	}
	for i, list := range lists {
		for j := range list.Items {
			var pod corev1.Pod
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[j].Object, &pod); err != nil {
				return nil, fmt.Errorf("read pod %s: %w", list.Items[j].GetName(), err)
			}
			if pod.Spec.NodeName == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			load := loads[pod.Spec.NodeName]
			load.MemoryBytes += podRequest(&pod, corev1.ResourceMemory).Value()
			if i > 0 { // a VM's pod asks for less than its vCPUs
				milliCPUs[pod.Spec.NodeName] += podRequest(&pod, corev1.ResourceCPU).MilliValue()
			}
			loads[pod.Spec.NodeName] = load
		}
	}
	for node, milli := range milliCPUs {
		load := loads[node]
		load.VCPUs += (milli + 999) / 1000 // rounded up once, not for each pod
		loads[node] = load
	}
	return loads, nil
}

func instanceEnded(vmi *unstructured.Unstructured) bool {
	phase := statusField(vmi, "phase")
	return phase == "Succeeded" || phase == "Failed"
}

// podRequest is how much of a resource the cluster keeps for a pod: its containers and the init containers that stay,
// or one of the others when that takes more, and what running the pod itself takes.
func podRequest(pod *corev1.Pod, name corev1.ResourceName) *resource.Quantity {
	total, most := resource.Quantity{}, resource.Quantity{}
	for _, c := range pod.Spec.InitContainers {
		request := c.Resources.Requests[name]
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			total.Add(request)
			continue
		}
		request = request.DeepCopy()
		request.Add(total) // those before it stay
		if request.Cmp(most) > 0 {
			most = request
		}
	}
	for _, c := range pod.Spec.Containers {
		total.Add(c.Resources.Requests[name])
	}
	if most.Cmp(total) > 0 {
		total = most
	}
	total.Add(pod.Spec.Overhead[name])
	return &total
}

// HostVMs returns what runs on a host, by ID. Names and projects' names are not in the cluster.
func (r *StatusReader) HostVMs(ctx context.Context, host string) ([]domain.HostVM, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("there is no cluster")
	}
	var machines, instances *sharedList
	var errs [2]error
	together(
		func() { machines, errs[0] = r.list(ctx, sharedListKey{resource: virtualMachines}) },
		func() { instances, errs[1] = r.list(ctx, sharedListKey{resource: vmInstances}) },
	)
	if err := errors.Join(errs[:]...); err != nil {
		return nil, err
	}
	vms := []domain.HostVM{}
	for i := range instances.items {
		vmi := &instances.items[i]
		if statusField(vmi, "nodeName") != host || instanceEnded(vmi) {
			continue
		}
		machine := machines.byName[vmi.GetName()]
		labels := vmi.GetLabels()
		if machine != nil && labels["fjord-cloud.io/project"] == "" {
			labels = machine.GetLabels()
		}
		vms = append(vms, domain.HostVM{
			ID: vmi.GetName(), Name: vmi.GetName(), ProjectID: labels["fjord-cloud.io/project"],
			ClusterID: labels[kubernetesClusterIDLabel], Status: runtimeStatus(machine, vmi, nil),
			VCPUs: int64(vcpus(vmi)), MemoryBytes: guestMemory(vmi),
			Movable: conditionOf(vmi, "LiveMigratable")["status"] == "True",
		})
	}
	slices.SortFunc(vms, func(a, b domain.HostVM) int { return cmp.Compare(a.ID, b.ID) })
	return vms, nil
}

// guestMemory is the memory a VM has, wherever it is written down.
func guestMemory(vmi *unstructured.Unstructured) int64 {
	for _, path := range [][]string{{"spec", "domain", "memory", "guest"}, {"spec", "domain", "resources", "requests", "memory"}} {
		if text, _, _ := unstructured.NestedString(vmi.Object, path...); text != "" {
			if quantity, err := resource.ParseQuantity(text); err == nil {
				return quantity.Value()
			}
		}
	}
	return 0
}

const (
	// hostNamesAge is how old what is known of the hosts' names may be.
	hostNamesAge = 5 * time.Minute
	// hostsEvery is how often the hosts are looked at, which has to be before a lease runs out: see leaseWatch. The
	// second look is after hostsAgain, when a node has renewed its lease, which it does every 10 seconds.
	hostsEvery = 30 * time.Second
	hostsAgain = 12 * time.Second
)

// hostNames has what every host seen since the start is called, also those that are gone.
type hostNames struct {
	mu     sync.Mutex
	names  map[string]bool
	readAt time.Time
}

func (h *hostNames) saw(nodes []unstructured.Unstructured, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.names == nil {
		h.names = map[string]bool{}
	}
	for i := range nodes {
		h.names[nodes[i].GetName()] = true
		addresses, _, _ := unstructured.NestedSlice(nodes[i].Object, "status", "addresses")
		for _, item := range addresses {
			address, _ := item.(map[string]any)
			if text, _ := address["address"].(string); text != "" {
				h.names[text] = true
			}
		}
	}
	h.readAt = now
}

// HostNames returns the names and addresses of the cluster's hosts, and whether these are all of them.
func (r *StatusReader) HostNames() (names []string, known bool) {
	r.names.mu.Lock()
	defer r.names.mu.Unlock()
	return slices.Sorted(maps.Keys(r.names.names)), time.Since(r.names.readAt) < hostNamesAge
}

// WatchHosts keeps up to date what the hosts are called, when each was last heard of, and where the disks are kept,
// until ctx ends.
func (r *StatusReader) WatchHosts(ctx context.Context) {
	for wait := hostsAgain; ; wait = hostsEvery {
		_ = crash.Call("look at the hosts", func() error {
			ctx, cancel := context.WithTimeout(ctx, sharedListTimeout)
			defer cancel()
			if _, err := r.hosts(ctx); err != nil {
				log.Printf("look at the hosts: %v", err)
			}
			return nil
		})
		_ = crash.Call("look at the storage", func() error {
			ctx, cancel := context.WithTimeout(ctx, sharedListTimeout)
			defer cancel()
			if err := r.lookAtStorage(ctx); err != nil {
				log.Printf("look at the storage: %v", err)
			}
			return nil
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
