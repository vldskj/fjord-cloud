package kubevirt

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func guardedProvisioner(applier Applier, guards ...domain.SubnetInside) *NetworkProvisioner {
	p := NewNetworkProvisioner("fjord-vms", "external", applier)
	p.UseSubnetGuard([]string{"10.0.0.0/8", "172.16.0.0/12"}, []string{"172.31.0.2", "8.8.8.8"},
		[]domain.IPRange{{First: netip.MustParseAddr("172.31.50.100"), Last: netip.MustParseAddr("172.31.50.103")}},
		func(context.Context, string) ([]domain.SubnetInside, error) { return guards, nil })
	return p
}

const tracked = "(ct.trk || eth.mcast || udp.dst == 547) && "

var insideOfA = []string{"10.1.0.0/24", "10.1.1.0/24"}

var guardOfA = []any{
	map[string]any{"direction": "from-lport", "priority": int64(1), "match": "ip4", "action": "allow-related"},
	map[string]any{"direction": "from-lport", "priority": int64(30000), "action": "reject",
		"match": tracked + "ip4.dst == {10.0.0.0/8, 172.16.0.0/12} && ip4.dst != {10.1.0.0/24, 10.1.1.0/24, 172.31.50.100/30, 172.31.0.2}"},
	map[string]any{"direction": "from-lport", "priority": int64(30000), "action": "reject",
		"match": tracked + "ip4.dst == {172.31.0.2} && (tcp.dst != 53 || udp.dst != 53 || ip.proto == {1, 2, 4, 41, 47, 50, 51, 132})"},
}

// The other subnets of the VPC open to a new one.
func TestCreateSubnetGuardsIt(t *testing.T) {
	applier := &recordingApplier{}
	a := publicSubnet("a", "10.1.0.0/24", 0)
	p := guardedProvisioner(applier, domain.SubnetInside{OVNSubnetName: a.OVNSubnetName, CIDRs: insideOfA}, domain.SubnetInside{OVNSubnetName: "b", CIDRs: insideOfA})
	a.Type = "private"
	if err := p.CreateSubnet(context.Background(), "vpc", a, nil); err != nil {
		t.Fatal(err)
	}
	if got := applier.resources[0]["spec"].(map[string]any)["acls"]; !reflect.DeepEqual(got, guardOfA) {
		t.Errorf("acls %v", got)
	}
	if want := map[string][]any{"b": guardOfA}; !reflect.DeepEqual(applier.subnetACLs, want) {
		t.Errorf("wrote %v", applier.subnetACLs)
	}
}

func TestCreateSubnetNeedsItsGuard(t *testing.T) {
	applier := &recordingApplier{}
	if err := guardedProvisioner(applier).CreateSubnet(context.Background(), "vpc", publicSubnet("a", "10.1.0.0/24", 0), nil); err == nil || len(applier.resources) != 0 {
		t.Errorf("%v, made %v", err, applier.resources)
	}
}

func TestSyncSubnetGuards(t *testing.T) {
	guards := []domain.SubnetInside{{OVNSubnetName: "a", CIDRs: insideOfA}, {OVNSubnetName: "b", CIDRs: insideOfA}}
	applier := &recordingApplier{}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background(), "vpc"); err != nil {
		t.Fatal(err)
	}
	if want := map[string][]any{"a": guardOfA, "b": guardOfA}; !reflect.DeepEqual(applier.subnetACLs, want) {
		t.Errorf("wrote %v", applier.subnetACLs)
	}
	// One that fails is no reason to stop.
	down := errors.New("down")
	applier = &recordingApplier{subnetACLErr: down}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background(), "vpc"); !errors.Is(err, down) || len(applier.subnetACLs) != 2 {
		t.Errorf("down: %v, wrote %v", err, applier.subnetACLs)
	}
	// kube-ovn may refuse what was written.
	applier = &recordingApplier{subnetProblem: "bad acl"}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background(), "vpc"); err == nil || !strings.Contains(err.Error(), "bad acl") {
		t.Errorf("refused: %v", err)
	}
	if err := NewNetworkProvisioner("fjord-vms", "external", applier).SyncSubnetGuards(context.Background(), "vpc"); err != nil {
		t.Errorf("without a guard: %v", err)
	}
}

func TestSetSubnetACLs(t *testing.T) {
	ctx := context.Background()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ovnSubnets: "SubnetList"},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kubeovn.io/v1", "kind": "Subnet", "metadata": map[string]any{"name": "s"}, "spec": map[string]any{"cidrBlock": "10.1.0.0/24"},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "message": "bad acl"}}},
		}})
	applier := &DynamicApplier{client: client}
	for range 2 { // each write has kube-ovn make the rules again, so the second time there is none
		if problem, err := applier.SetSubnetACLs(ctx, "s", guardOfA); err != nil || problem != "bad acl" {
			t.Fatalf("%q, %v", problem, err)
		}
	}
	subnet, err := client.Resource(ovnSubnets).Get(ctx, "s", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if spec := subnet.Object["spec"].(map[string]any); !reflect.DeepEqual(spec["acls"], guardOfA) || spec["cidrBlock"] != "10.1.0.0/24" {
		t.Errorf("spec %v", spec)
	}
	writes := 0
	for _, action := range client.Actions() {
		if action.GetVerb() != "get" {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("%d writes, want 1", writes)
	}
	if problem, err := applier.SetSubnetACLs(ctx, "gone", guardOfA); problem != "" || err != nil {
		t.Errorf("a subnet that is gone: %q, %v", problem, err)
	}
}

func TestPrefixesOfARange(t *testing.T) {
	for in, want := range map[[2]string][]string{
		{"172.31.50.100", "172.31.50.199"}:     {"172.31.50.100/30", "172.31.50.104/29", "172.31.50.112/28", "172.31.50.128/26", "172.31.50.192/29"},
		{"10.0.0.7", "10.0.0.7"}:               {"10.0.0.7/32"},
		{"0.0.0.0", "255.255.255.255"}:         {"0.0.0.0/0"},
		{"255.255.255.254", "255.255.255.255"}: {"255.255.255.254/31"},
	} {
		if got := rangePrefixes(domain.IPRange{First: netip.MustParseAddr(in[0]), Last: netip.MustParseAddr(in[1])}); !reflect.DeepEqual(got, want) {
			t.Errorf("%v: %v", in, got)
		}
	}
}

// kube-ovn sorts the addresses it does not hand out and adds the gateway. Any other list would be a change at every
// write, and at every change kube-ovn takes the subnet's rules away for a moment.
func TestReservedAddressesAreWrittenAsKubeOVNKeepsThem(t *testing.T) {
	subnet := publicSubnet("a", "10.1.0.0/24", 0)
	subnet.Gateway = "10.1.0.1"
	got := BuildSubnetResource("fjord-vms", "vpc", subnet, "10.1.0.30", "10.1.0.200", "10.1.0.30")["spec"].(map[string]any)["excludeIps"]
	if want := []any{"10.1.0.1", "10.1.0.200", "10.1.0.253", "10.1.0.254", "10.1.0.30"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public: %v, want %v", got, want)
	}
	subnet.Type = "private"
	got = BuildSubnetResource("fjord-vms", "vpc", subnet)["spec"].(map[string]any)["excludeIps"]
	if want := []any{"10.1.0.1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("private: %v, want %v", got, want)
	}
}
