package kubevirt

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// TestNetworkCallsAreTheOnesInAPINeeds has the network code make its calls, and holds apiNeeds to them both ways: the
// other tests hold the manifests to apiNeeds.
func TestNetworkCallsAreTheOnesInAPINeeds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		ovnVPCs: "VpcList", ovnSubnets: "SubnetList", ovnIPs: "IPList", ovnSecurityGroups: "SecurityGroupList",
		ovnIptablesEIPs: "IptablesEIPList", ovnIptablesFIPRules: "IptablesFIPRuleList",
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}: "VirtualMachineList",
		dataVolumeGVR: "DataVolumeList", pvcGVR: "PersistentVolumeClaimList", volumeSnapshotGVR: "VolumeSnapshotList",
		vmInstances: "VirtualMachineInstanceList", deployments: "DeploymentList", tenantControlPlanes: "TenantControlPlaneList", corePods: "PodList", leases: "LeaseList",
		{Version: "v1", Resource: "nodes"}:                                                    "NodeList",
		{Group: "kubeovn.io", Version: "v1", Resource: "vpc-nat-gateways"}:                    "VpcNatGatewayList",
		{Group: "k8s.cni.cncf.io", Version: "v1", Resource: "network-attachment-definitions"}: "NetworkAttachmentDefinitionList",
	})
	applier := &DynamicApplier{client: client}
	network := domain.Network{ID: "x", ProjectID: "data", OVNVPCName: "vpc", CIDR: "10.1.0.0/16"}
	subnet := domain.Subnet{ID: "s", ProjectID: "data", NetworkID: "x", Type: "public", CIDR: "10.1.0.0/24", Gateway: "10.1.0.1", OVNSubnetName: "s", NADName: "nad"}
	public := []domain.Subnet{subnet}
	floating := domain.FloatingIP{ID: "f", Address: "172.31.50.101", Target: &domain.FloatingIPTarget{OVNName: "fjord-fip-f", PrivateIP: "10.1.0.5"}}
	group := domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: "g", ProjectID: "data", OVNName: "g"}}
	lb := domain.LoadBalancer{ID: "lb", ProjectID: "data", NetworkID: "x", SubnetID: "s", PrivateIP: "10.1.0.252", OVNName: "fjord-lb",
		Listeners: []domain.LoadBalancerListener{{Port: 80, TargetPort: 80, Algorithm: domain.AlgorithmRoundRobin, AllowedCIDRs: []string{"0.0.0.0/0"}}}}
	dns := domain.VPCDNS{Network: network, Subnet: subnet, PrivateIP: "10.1.0.253", PublicSubnets: public}
	status := NewStatusReader("fjord-vms", "fast", client)

	eip, node := guardedProvisioner(applier), guardedProvisioner(applier)
	node.UseNodeEgress("image", nil, nil)
	for _, p := range []*NetworkProvisioner{eip, node} {
		p.UseNetworkGuard(func(context.Context) ([]domain.VPCRanges, error) {
			return []domain.VPCRanges{{ID: "x", CIDRs: []string{network.CIDR}}}, nil
		})
		p.UseLoadBalancers("haproxy", func(context.Context, string) ([]string, error) { return nil, nil })
		p.UseVPCDNS("coredns", "tools", "198.18.0.53", nil)
	}
	do := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	for _, p := range []*NetworkProvisioner{eip, node} {
		p.guard.lookup = func(context.Context, string) ([]domain.SubnetInside, error) {
			return []domain.SubnetInside{{OVNSubnetName: "s", CIDRs: []string{subnet.CIDR}}}, nil
		}
		for range 2 { // the second time everything is there already
			do("create vpc", p.CreateNetwork(ctx, network))
			do("create subnet", p.CreateSubnet(ctx, network.OVNVPCName, subnet, public))
			do("guard subnets", p.SyncSubnetGuards(ctx, network.OVNVPCName))
			do("attach", p.AttachFloatingIP(ctx, network.OVNVPCName, floating, public))
			do("write group", p.ApplySecurityGroup(ctx, group))
			_, err := p.ReplaceSecurityGroup(ctx, group)
			do("replace group", err)
			do("sync network guards", p.SyncNetworkGuards(ctx))
			do("guard load balancers", p.GuardLoadBalancerPods(ctx, []domain.LoadBalancer{lb}))
			_, err = p.SecurityGroupDrift(ctx, []domain.SecurityGroupDetail{group}, []domain.VMSecurityGroups{{VM: domain.VirtualMachine{ID: "vm"}, Subnet: subnet}})
			do("compare", err)
			do("write load balancer", p.ApplyLoadBalancer(ctx, lb, subnet, network.OVNVPCName))
			do("write dns server", p.ApplyVPCDNS(ctx, dns, nil))
		}
		do("delete load balancer", p.DeleteLoadBalancer(ctx, lb, subnet, network.OVNVPCName))
		do("delete dns server", p.DeleteVPCDNS(ctx, dns))
		do("release dns server", p.ReleaseVPCDNS(ctx, dns))
		do("reserve", p.ReserveSubnetIP(ctx, network.OVNVPCName, subnet, "10.1.0.9"))
		do("give back", p.ReleaseSubnetIP(ctx, network.OVNVPCName, subnet, "10.1.0.9"))
		do("sync groups", p.SyncSecurityGroups(ctx, func(context.Context) ([]domain.SecurityGroupDetail, error) { return nil, nil }))
		do("delete leftovers", p.DeleteLeftoverFloatingIPs(ctx, func(context.Context) ([]domain.FloatingIPNetwork, error) { return nil, nil }))
		do("wait for a subnet", applier.WaitSubnetUnused(ctx, subnet.OVNSubnetName))
		_, err := status.GetPreflight(ctx)
		do("check the cluster", err)
		_, err = status.ProjectLeftovers(ctx, "fjord-kubernetes", "data")
		do("list leftovers", err)
		_, err = status.SubnetAddresses(ctx, subnet)
		do("list addresses", err)
		do("delete subnet", p.DeleteSubnet(ctx, network.OVNVPCName, subnet, nil))
		do("delete vpc", p.DeleteNetwork(ctx, network))
	}

	// What does not go is touched after a while.
	do("attach", eip.AttachFloatingIP(ctx, "vpc", floating, public))
	client.PrependReactor("delete", "*", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	short, cancel := context.WithTimeout(ctx, deleteNudgeInterval+4*deletePollInterval)
	defer cancel()
	var wg sync.WaitGroup
	for _, kind := range []string{"IptablesEIP", "IptablesFIPRule"} {
		wg.Go(func() {
			if err := applier.DeleteAndWait(short, kubeOVNReference(kind, "fjord-fip-f"), time.Millisecond); err == nil {
				t.Errorf("%s is gone", kind)
			}
		})
	}
	wg.Wait()

	used := map[string][]string{}
	for _, action := range client.Actions() {
		if r := action.GetResource(); r.Group == "kubeovn.io" && !slices.Contains(used[r.Resource], action.GetVerb()) {
			used[r.Resource] = append(used[r.Resource], action.GetVerb())
		}
	}
	for _, need := range apiNeeds[""] {
		kind, list, _ := strings.Cut(need, ": ")
		resource, ok := strings.CutPrefix(kind, "kubeovn.io/")
		if !ok {
			continue
		}
		verbs := strings.Fields(list)
		slices.Sort(verbs)
		slices.Sort(used[resource])
		if !slices.Equal(used[resource], verbs) {
			t.Errorf("%s: called with %v, apiNeeds has %v", resource, used[resource], verbs)
		}
		delete(used, resource)
	}
	if len(used) > 0 {
		t.Errorf("not in apiNeeds: %v", used)
	}
}
