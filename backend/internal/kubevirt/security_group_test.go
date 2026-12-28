package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func ptr[T any](v T) *T { return &v }

func TestBuildSecurityGroupResource(t *testing.T) {
	got := BuildSecurityGroupResource(domain.SecurityGroupDetail{
		SecurityGroup: domain.SecurityGroup{ID: "sg-1", ProjectID: "data", NetworkID: "data-web", OVNName: "fjord-sg-1"},
		Rules: []domain.SecurityGroupRule{
			{Direction: "outbound", Protocol: "all", RemoteCIDR: ptr("0.0.0.0/0")},
			{Direction: "inbound", Protocol: "tcp", PortMin: ptr(80), PortMax: ptr(90), RemoteCIDR: ptr("10.0.0.0/8")},
			{Direction: "inbound", Protocol: "icmp", RemoteGroupID: ptr("sg-2"), RemoteGroupOVNName: "fjord-sg-2"},
		},
	})
	want := map[string]any{
		"ingressRules": []any{
			map[string]any{"ipVersion": "ipv4", "priority": int64(2), "policy": "allow", "protocol": "tcp", "remoteType": "address", "remoteAddress": "10.0.0.0/8", "portRangeMin": int64(80), "portRangeMax": int64(90)},
			map[string]any{"ipVersion": "ipv4", "priority": int64(2), "policy": "allow", "protocol": "icmp", "remoteType": "securityGroup", "remoteSecurityGroup": "fjord-sg-2"},
		},
		"egressRules": []any{
			map[string]any{"ipVersion": "ipv4", "priority": int64(2), "policy": "allow", "protocol": "all", "remoteType": "address", "remoteAddress": "0.0.0.0/0"},
		},
	}
	if !reflect.DeepEqual(got["spec"], want) {
		t.Errorf("spec:\n got %v\nwant %v", got["spec"], want)
	}
	meta := got["metadata"].(map[string]any)
	if meta["name"] != "fjord-sg-1" || meta["labels"].(map[string]any)["app.kubernetes.io/managed-by"] != "fjord" {
		t.Errorf("metadata: %v", meta)
	}
}

const (
	sgAnnotation           = "fjord-net-data-web-a.fjord-vms.ovn.kubernetes.io/security_groups"
	portSecurityAnnotation = "fjord-net-data-web-a.fjord-vms.ovn.kubernetes.io/port_security"
)

func TestVirtualMachineIsCreatedWithItsSecurityGroups(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "data-vm"},
		Subnet:         &domain.Subnet{NADName: "fjord-net-data-web-a"},
		SecurityGroups: []domain.SecurityGroupRef{{OVNName: "fjord-sg-1"}, {OVNName: "fjord-sg-2"}},
	}
	annotations := func(plan domain.VirtualMachineProvisioningPlan) map[string]any {
		vm := BuildResources("fjord-vms", "sc", plan).VirtualMachine
		got, _, _ := unstructured.NestedMap(vm, "spec", "template", "metadata", "annotations")
		return got
	}
	// port_security keeps the VM from sending with another VM's address, which rules go by.
	if got := annotations(plan); !reflect.DeepEqual(got, map[string]any{sgAnnotation: "fjord-sg-1,fjord-sg-1-b,fjord-sg-2,fjord-sg-2-b", portSecurityAnnotation: "true"}) {
		t.Errorf("annotations %v", got)
	}
	plan.Subnet, plan.SecurityGroups = nil, nil
	if got := annotations(plan); len(got) != 0 {
		t.Errorf("a VM on the pod network got %v", got)
	}
}

func TestSetVirtualMachineSecurityGroups(t *testing.T) {
	vm := domain.VirtualMachine{ID: "data-vm"}
	subnet := domain.Subnet{NADName: "fjord-net-data-web-a"}
	run := func(applier *recordingApplier, groups ...domain.SecurityGroupRef) error {
		return NewNetworkProvisioner("fjord-vms", "", applier).SetVirtualMachineSecurityGroups(context.Background(), vm, subnet, groups)
	}
	annotations := func(groups, portSecurity any) map[string]any {
		return map[string]any{"annotations": map[string]any{sgAnnotation: groups, portSecurityAnnotation: portSecurity}}
	}

	applier := &recordingApplier{}
	if err := run(applier, domain.SecurityGroupRef{OVNName: "fjord-sg-1"}); err != nil {
		t.Fatal(err)
	}
	// The VM first, so a launcher pod made in between already starts with the new groups.
	if len(applier.patchedResources) != 2 || applier.patchedResources[0]["kind"] != "VirtualMachine" || applier.patchedResources[1]["kind"] != "VirtualMachineInstance" {
		t.Fatalf("patched %v", applier.patchedResources)
	}
	template := applier.patchedResources[0]["spec"].(map[string]any)["template"].(map[string]any)
	if !reflect.DeepEqual(template, map[string]any{"metadata": annotations("fjord-sg-1,fjord-sg-1-b", "true")}) {
		t.Errorf("vm template patch %v", template)
	}
	if len(applier.patchedPods) != 1 || applier.patchedPods[0].selector != "fjord-cloud.io/vm-id=data-vm" || !reflect.DeepEqual(applier.patchedPods[0].patch, map[string]any{"metadata": annotations("fjord-sg-1,fjord-sg-1-b", "true")}) {
		t.Errorf("pod patch %v", applier.patchedPods)
	}

	// No groups removes both annotations, so a VM from before security groups is as it was.
	applier = &recordingApplier{}
	if err := run(applier); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applier.patchedPods[0].patch, map[string]any{"metadata": annotations(nil, nil)}) {
		t.Errorf("pod patch without groups %v", applier.patchedPods)
	}

	// A VM that is off has no instance.
	applier = &recordingApplier{patchErrs: map[string]error{"VirtualMachineInstance": apierrors.NewNotFound(schema.GroupResource{}, "data-vm")}}
	if err := run(applier); err != nil || len(applier.patchedPods) != 1 {
		t.Errorf("stopped VM: %v, pods %v", err, applier.patchedPods)
	}
	for _, kind := range []string{"VirtualMachine", "VirtualMachineInstance"} {
		if err := run(&recordingApplier{patchErrs: map[string]error{kind: errors.New("boom")}}); err == nil {
			t.Errorf("%s patch failure was ignored", kind)
		}
	}
}

// One that is there but differs is left to the loop, which goes from one to the next.
func TestSyncSecurityGroupsAppliesMissingAndRemovesUnknown(t *testing.T) {
	applier := &recordingApplier{securityGroups: []string{"fjord-sg-1", "fjord-sg-gone"}}
	err := NewNetworkProvisioner("fjord-vms", "", applier).SyncSecurityGroups(context.Background(), func(context.Context) ([]domain.SecurityGroupDetail, error) {
		return []domain.SecurityGroupDetail{
			{SecurityGroup: domain.SecurityGroup{OVNName: "fjord-sg-1"}},
			{SecurityGroup: domain.SecurityGroup{OVNName: "fjord-sg-2"}},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	names := func(resources []map[string]any) (out []string) {
		for _, r := range resources {
			out = append(out, r["metadata"].(map[string]any)["name"].(string))
		}
		return out
	}
	if got := names(applier.resources); !reflect.DeepEqual(got, []string{"fjord-sg-2"}) {
		t.Errorf("applied %v", got)
	}
	if got := names(applier.deletedResources); !reflect.DeepEqual(got, []string{"fjord-sg-gone"}) {
		t.Errorf("deleted %v", got)
	}

	// Groups are not known when the database cannot be read, so none may be deleted.
	applier = &recordingApplier{securityGroups: []string{"fjord-sg-1"}}
	err = NewNetworkProvisioner("fjord-vms", "", applier).SyncSecurityGroups(context.Background(), func(context.Context) ([]domain.SecurityGroupDetail, error) {
		return nil, errors.New("database down")
	})
	if err == nil || len(applier.deletedResources) != 0 {
		t.Errorf("database down: %v, deleted %v", err, applier.deletedResources)
	}
}

func clusterObject(apiVersion, kind, namespace, name string, labels map[string]any, status map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name, "labels": labels}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta, "status": status}}
}

func TestDynamicApplierPatchesPodsAndListsSecurityGroups(t *testing.T) {
	vmLabels := map[string]any{"fjord-cloud.io/vm-id": "data-vm"}
	objects := []runtime.Object{
		clusterObject("v1", "Pod", "fjord-vms", "running", vmLabels, map[string]any{"phase": "Running"}),
		clusterObject("v1", "Pod", "fjord-vms", "pending", vmLabels, map[string]any{"phase": "Pending"}),
		clusterObject("v1", "Pod", "fjord-vms", "done", vmLabels, map[string]any{"phase": "Succeeded"}),
		clusterObject("v1", "Pod", "fjord-vms", "other", map[string]any{"fjord-cloud.io/vm-id": "x"}, map[string]any{"phase": "Running"}),
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		corePods: "PodList", ovnSecurityGroups: "SecurityGroupList",
	}, objects...)
	applier := &DynamicApplier{client: client}
	ctx := context.Background()
	// Created through the client: given as objects, the fake would file them under the wrong plural.
	for name, labels := range map[string]map[string]any{
		"ours": {"app.kubernetes.io/managed-by": "fjord"}, "lb": {"app.kubernetes.io/managed-by": "fjord-load-balancer"}, "theirs": nil,
	} {
		if _, err := client.Resource(ovnSecurityGroups).Create(ctx, clusterObject("kubeovn.io/v1", "SecurityGroup", "", name, labels, nil), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := applier.PatchPods(ctx, "fjord-vms", "fjord-cloud.io/vm-id=data-vm", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"a": "b"}}}); err != nil {
		t.Fatal(err)
	}
	patched := map[string]bool{}
	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" {
			patched[action.(interface{ GetName() string }).GetName()] = true
		}
	}
	if !reflect.DeepEqual(patched, map[string]bool{"running": true, "pending": true}) {
		t.Errorf("patched %v", patched)
	}
	got, err := applier.ListSecurityGroups(ctx)
	if slices.Sort(got); err != nil || !reflect.DeepEqual(got, []string{"lb", "ours"}) {
		t.Errorf("security groups %v %v", got, err)
	}
}

// The address is the one on the pod the instance runs in, whatever the instance's status says.
func TestVirtualMachineIPs(t *testing.T) {
	vmi := func(name, project, phase string) *unstructured.Unstructured {
		o := clusterObject("kubevirt.io/v1", "VirtualMachineInstance", "fjord-vms", name, map[string]any{"fjord-cloud.io/project": project}, map[string]any{
			"phase": phase, "nodeName": "node-1", "interfaces": []any{map[string]any{"ipAddress": "10.0.1.99"}},
		})
		o.SetUID(types.UID("uid-" + name))
		o.Object["spec"] = map[string]any{"networks": []any{map[string]any{"name": "net1", "multus": map[string]any{"networkName": "fjord-vms/net-a"}}}}
		return o
	}
	pod := func(name, vm, project, node, phase, ip string) *unstructured.Unstructured {
		o := clusterObject("v1", "Pod", "fjord-vms", name, map[string]any{
			"kubevirt.io": "virt-launcher", "kubevirt.io/created-by": "uid-" + vm, "fjord-cloud.io/project": project,
		}, map[string]any{"phase": phase})
		o.Object["spec"] = map[string]any{"nodeName": node}
		if ip != "" {
			o.SetAnnotations(map[string]string{"net-a.fjord-vms.ovn.kubernetes.io/ip_address": ip, "net-b.fjord-vms.ovn.kubernetes.io/ip_address": "10.0.2.1"})
		}
		return o
	}
	onPodNetwork := vmi("data-podnet", "data", "Running")
	onPodNetwork.Object["spec"] = map[string]any{"networks": []any{map[string]any{"name": "default", "pod": map[string]any{}}}}
	stopping := vmi("data-stopping", "data", "Running")
	now := metav1.Now()
	stopping.SetDeletionTimestamp(&now)
	stopping.SetFinalizers([]string{"x"})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		vmInstances: "VirtualMachineInstanceList", corePods: "PodList",
	},
		vmi("data-a", "data", "Running"), pod("a", "data-a", "data", "node-1", "Running", "10.0.1.5"),
		pod("a-target", "data-a", "data", "node-2", "Running", "10.0.1.6"),        // of a live migration
		pod("a-old", "data-a", "data", "node-1", "Succeeded", "10.0.1.7"),         // of an earlier migration
		pod("a-before", "data-a-before", "data", "node-1", "Running", "10.0.1.8"), // of the VM's instance before a restart
		vmi("data-bare", "data", "Running"), pod("bare", "data-bare", "data", "node-1", "Running", ""),
		vmi("data-podless", "data", "Running"),
		// At the end of a live migration: the pod it left is done, and the instance does not say yet where it is.
		vmi("data-moved", "data", "Running"), pod("moved-from", "data-moved", "data", "node-1", "Succeeded", "10.0.1.11"),
		pod("moved-to", "data-moved", "data", "node-2", "Running", "10.0.1.11"),
		vmi("data-unsure", "data", "Running"), pod("unsure-from", "data-unsure", "data", "node-1", "Succeeded", "10.0.1.12"),
		pod("unsure-to", "data-unsure", "data", "node-2", "Running", "10.0.1.13"),
		// The address of a pod that is done may be another VM's by now.
		vmi("data-ended", "data", "Running"), pod("ended", "data-ended", "data", "node-1", "Succeeded", "10.0.1.14"),
		vmi("data-starting", "data", "Scheduled"), pod("starting", "data-starting", "data", "node-1", "Running", "10.0.1.9"),
		stopping, pod("stopping", "data-stopping", "data", "node-1", "Running", "10.0.1.10"),
		onPodNetwork, pod("podnet", "data-podnet", "data", "node-1", "Running", ""),
		vmi("other-a", "other", "Running"), pod("other", "other-a", "other", "node-1", "Running", "10.0.1.5"),
	)
	got, err := NewStatusReader("fjord-vms", "", client).VirtualMachineIPs(context.Background(), "data")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"data-a": "10.0.1.5", "data-bare": "", "data-podless": "", "data-podnet": "",
		"data-moved": "10.0.1.11", "data-unsure": "", "data-ended": ""}) {
		t.Errorf("%v %v", got, err)
	}
	got, err = NewStatusReader("fjord-vms", "", client).VirtualMachineIPs(context.Background(), "")
	if err != nil || len(got) != 8 || got["data-a"] != "10.0.1.5" || got["other-a"] != "10.0.1.5" {
		t.Errorf("of all projects: %v %v", got, err)
	}
}

func TestSecurityGroupsInUse(t *testing.T) {
	vmi := clusterObject("kubevirt.io/v1", "VirtualMachineInstance", "fjord-vms", "data-a", map[string]any{"fjord-cloud.io/project": "data"}, nil)
	vmi.SetAnnotations(map[string]string{"net.fjord-vms.ovn.kubernetes.io/security_groups": "fjord-sg-1,fjord-sg-22"})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{vmInstances: "VirtualMachineInstanceList"}, vmi)
	for name, want := range map[string]bool{"fjord-sg-1": true, "fjord-sg-22": true, "fjord-sg-2": false} {
		got, err := NewStatusReader("fjord-vms", "", client).SecurityGroupsInUse(context.Background(), "data", []domain.SecurityGroup{{OVNName: "fjord-sg-other"}, {OVNName: name}})
		if err != nil || got != want {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}

func TestSecurityGroupDrift(t *testing.T) {
	object := func(apiVersion, kind, name string, content map[string]any) *unstructured.Unstructured {
		o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": "fjord-vms"}}
		for key, value := range content {
			if more, ok := value.(map[string]any); ok && key == "metadata" {
				for k, v := range more {
					o["metadata"].(map[string]any)[k] = v
				}
				continue
			}
			o[key] = value
		}
		return &unstructured.Unstructured{Object: o}
	}
	on := func(groups string) map[string]any {
		groups = strings.ReplaceAll(groups, "b", "b,b-b") // with its twin
		return map[string]any{"annotations": map[string]any{sgAnnotation: groups, portSecurityAnnotation: "true"}}
	}
	vm := func(name string, metadata map[string]any) *unstructured.Unstructured {
		return object("kubevirt.io/v1", "VirtualMachine", name, map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": metadata}}})
	}
	instance := func(name string, metadata map[string]any) *unstructured.Unstructured {
		return object("kubevirt.io/v1", "VirtualMachineInstance", name, map[string]any{"metadata": metadata})
	}
	pod := func(vm, phase string, metadata map[string]any) *unstructured.Unstructured {
		metadata["labels"] = map[string]any{vmIDLabel: vm}
		return object("v1", "Pod", "virt-launcher-"+vm+"-"+strings.ToLower(phase), map[string]any{"metadata": metadata, "status": map[string]any{"phase": phase}})
	}
	detail := func(name string, rules ...domain.SecurityGroupRule) domain.SecurityGroupDetail {
		return domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: name, OVNName: name}, Rules: rules}
	}
	group := func(g domain.SecurityGroupDetail) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: BuildSecurityGroupResource(g)}
		o.SetNamespace("")
		return o
	}
	out := domain.SecurityGroupRule{Direction: "outbound", Protocol: "all", RemoteCIDR: ptr("0.0.0.0/0")}
	ssh := domain.SecurityGroupRule{Direction: "inbound", Protocol: "tcp", PortMin: ptr(22), PortMax: ptr(22), RemoteCIDR: ptr("10.0.0.0/8")}
	ping := domain.SecurityGroupRule{Direction: "inbound", Protocol: "icmp", RemoteCIDR: ptr("10.0.0.0/8")}

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ovnSecurityGroups: "SecurityGroupList", kubernetesWorkerVMs: "VirtualMachineList", vmInstances: "VirtualMachineInstanceList", corePods: "PodList",
	},
		vm("same", map[string]any{"annotations": map[string]any{sgAnnotation: "b-b,b", portSecurityAnnotation: "true"}}), instance("same", on("b")), pod("same", "Running", on("b")), pod("same", "Succeeded", on("old")),
		vm("off", on("b")),
		vm("definition", on("a")), instance("definition", on("b")), pod("definition", "Running", on("b")),
		vm("instance", on("b")), instance("instance", on("a")), pod("instance", "Running", on("b")),
		vm("pod", on("b")), instance("pod", on("b")), pod("pod", "Running", on("b,c")),
		vm("bare", map[string]any{}),
		vm("spoofs", map[string]any{"annotations": map[string]any{sgAnnotation: "b,b-b"}}),
		vm("before-groups", map[string]any{}),
	)
	lb := func(name string, ports ...int) domain.SecurityGroupDetail {
		l := domain.LoadBalancer{ID: name, OVNName: name}
		for _, port := range ports {
			l.Listeners = append(l.Listeners, domain.LoadBalancerListener{Port: port, AllowedCIDRs: []string{"0.0.0.0/0"}})
		}
		return l.SecurityGroup()
	}
	for _, g := range []domain.SecurityGroupDetail{lb("lb-kept", 443, 80), lb("lb-changed", 80), detail("kept", ping, out, ssh), detail("more", ssh, ping, out), detail("less", out), detail("no-out", ssh)} {
		if _, err := client.Resource(ovnSecurityGroups).Create(context.Background(), group(g), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	client.ClearActions()

	var vms []domain.VMSecurityGroups
	for _, name := range []string{"same", "off", "definition", "instance", "pod", "bare", "spoofs", "not-there"} {
		vms = append(vms, domain.VMSecurityGroups{VM: domain.VirtualMachine{ID: name}, Subnet: domain.Subnet{NADName: "fjord-net-data-web-a"}, Groups: []domain.SecurityGroupRef{{OVNName: "b"}}})
	}
	vms = append(vms, domain.VMSecurityGroups{VM: domain.VirtualMachine{ID: "before-groups"}, Subnet: domain.Subnet{NADName: "fjord-net-data-web-a"}})
	groups := []domain.SecurityGroupDetail{detail("kept", ssh, ping, out), detail("more", ssh, out), detail("less", ssh, out), detail("no-out", ssh, out), detail("missing", out), lb("lb-kept", 80, 443), lb("lb-changed", 81), lb("lb-missing", 80)}

	got, err := NewNetworkProvisioner("fjord-vms", "", &DynamicApplier{client: client}).SecurityGroupDrift(context.Background(), groups, vms)
	if err != nil {
		t.Fatal(err)
	}
	want := domain.SecurityGroupDrift{
		Groups:  map[string]bool{"more": true, "less": true, "no-out": true, "missing": true, "lb-changed": true, "lb-missing": true},
		VMs:     map[string]bool{"definition": true, "instance": true, "pod": true, "bare": true, "spoofs": true},
		Pending: []string{"kept", "lb-kept"}, // no kube-ovn here
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("drift\n got %v\nwant %v", got, want)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() != "list" {
			t.Errorf("%s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
}
