package kubevirt

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func guardedProvisioner(applier Applier, guards ...domain.SubnetInside) *NetworkProvisioner {
	p := NewNetworkProvisioner("fjord-vms", "external", applier)
	p.UseSubnetGuard([]string{"10.0.0.0/8", "172.16.0.0/12"}, []string{"172.31.0.2", "8.8.8.8"},
		[]domain.IPRange{{First: netip.MustParseAddr("172.31.50.100"), Last: netip.MustParseAddr("172.31.50.103")}},
		func(context.Context, string) ([]domain.SubnetInside, error) { return guards, nil })
	return p
}

var guardOfA = []any{
	map[string]any{"direction": "from-lport", "priority": int64(1), "match": "ip4", "action": "allow-related"},
	map[string]any{"direction": "from-lport", "priority": int64(30000), "action": "reject",
		"match": "ip4.dst == {10.0.0.0/8, 172.16.0.0/12} && ip4.dst != {10.1.0.0/16, 172.31.50.100/30, 172.31.0.2}"},
	map[string]any{"direction": "from-lport", "priority": int64(30000), "action": "reject",
		"match": "ip4.dst == {172.31.0.2} && (tcp.dst != 53 || udp.dst != 53 || ip.proto != {6, 17})"},
}

func TestCreateSubnetGuardsIt(t *testing.T) {
	applier := &recordingApplier{}
	a := publicSubnet("a", "10.1.0.0/24", 0)
	p := guardedProvisioner(applier, domain.SubnetInside{OVNSubnetName: a.OVNSubnetName, CIDRs: []string{"10.1.0.0/16"}},
		domain.SubnetInside{OVNSubnetName: "b", CIDRs: []string{"10.1.0.0/16"}})
	a.Type = "private"
	if err := p.CreateSubnet(context.Background(), "vpc", a, nil); err != nil {
		t.Fatal(err)
	}
	if got := applier.resources[0]["spec"].(map[string]any)["acls"]; !reflect.DeepEqual(got, guardOfA) {
		t.Errorf("acls %v", got)
	}
	if len(applier.patchedResources) != 0 {
		t.Errorf("patched %v", applier.patchedResources)
	}
}

// A VPC from before VPCs had a range is as large as its subnets, so a new one changes the others.
func TestCreateSubnetWidensTheOthersOfAnOldVPC(t *testing.T) {
	applier := &recordingApplier{}
	a := publicSubnet("a", "10.1.0.0/24", 0)
	a.Type = "private"
	both := []string{"10.1.0.0/24", "10.2.0.0/24"}
	p := guardedProvisioner(applier, domain.SubnetInside{OVNSubnetName: a.OVNSubnetName, CIDRs: both}, domain.SubnetInside{OVNSubnetName: "b", CIDRs: both})
	if err := p.CreateSubnet(context.Background(), "vpc", a, nil); err != nil {
		t.Fatal(err)
	}
	if len(applier.patchedResources) != 1 || applier.patchedResources[0]["metadata"].(map[string]any)["name"] != "b" {
		t.Errorf("patched %v", applier.patchedResources)
	}
}

func TestCreateSubnetNeedsItsGuard(t *testing.T) {
	applier := &recordingApplier{}
	if err := guardedProvisioner(applier).CreateSubnet(context.Background(), "vpc", publicSubnet("a", "10.1.0.0/24", 0), nil); err == nil || len(applier.resources) != 0 {
		t.Errorf("%v, made %v", err, applier.resources)
	}
}

func TestSyncSubnetGuards(t *testing.T) {
	guards := []domain.SubnetInside{{OVNSubnetName: "a", CIDRs: []string{"10.1.0.0/16"}}, {OVNSubnetName: "b", CIDRs: []string{"10.1.0.0/16"}}}
	applier := &recordingApplier{}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(applier.patchedResources) != 2 || !reflect.DeepEqual(applier.patchedResources[0]["spec"], map[string]any{"acls": guardOfA}) {
		t.Errorf("patched %v", applier.patchedResources)
	}
	// One that is gone from the cluster is no reason to stop, nor is one that fails.
	applier = &recordingApplier{patchErr: apierrors.NewNotFound(schema.GroupResource{Resource: "subnets"}, "a")}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background()); err != nil || len(applier.patchedResources) != 2 {
		t.Errorf("gone: %v, %d patched", err, len(applier.patchedResources))
	}
	down := errors.New("down")
	applier = &recordingApplier{patchErr: down}
	if err := guardedProvisioner(applier, guards...).SyncSubnetGuards(context.Background()); !errors.Is(err, down) || len(applier.patchedResources) != 2 {
		t.Errorf("down: %v, %d patched", err, len(applier.patchedResources))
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
