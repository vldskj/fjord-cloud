package kubevirt

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestCovers(t *testing.T) {
	type m = map[string]any
	for name, c := range map[string]struct {
		live, want any
		covered    bool
	}{
		"defaults added by the cluster": {m{"a": "x", "b": m{"c": int64(1), "d": true}}, m{"b": m{"c": 1}}, true},
		"another value":                 {m{"a": "x"}, m{"a": "y"}, false},
		"a missing field":               {m{}, m{"a": "x"}, false},
		"null is an absent field":       {m{"b": "x"}, m{"a": nil}, true},
		"null for one that is there":    {m{"a": "x"}, m{"a": nil}, false},
		"defaults inside a list":        {[]any{m{"a": 1, "b": 2}}, []any{m{"a": 1}}, true},
		"a longer list":                 {[]any{"a", "b"}, []any{"a"}, false},
		"another order":                 {[]any{"a", "b"}, []any{"b", "a"}, false},
		"an empty list is no list":      {m{}, m{"a": []any{}}, true},
	} {
		if got, err := covers(c.live, c.want); err != nil || got != c.covered {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

func TestVPCDNSIsWrittenOnlyWhenDifferent(t *testing.T) {
	ctx := context.Background()
	d := testVPCDNS()
	pod := clusterObject("v1", "Pod", "fjord-vms", "dns-1", map[string]any{vpcDNSLabel: d.Network.ID}, map[string]any{"phase": "Running"})
	vpc := &unstructured.Unstructured{Object: kubeOVNReference("Vpc", d.Network.OVNVPCName)}
	vpc.Object["spec"] = map[string]any{"policyRoutes": []any{map[string]any{"priority": int64(7), "match": "of another version", "action": "drop"}}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{corePods: "PodList"},
		pod, vpc, &unstructured.Unstructured{Object: kubeOVNReference("Subnet", d.Subnet.OVNSubnetName)})
	p := NewNetworkProvisioner("fjord-vms", "external", &DynamicApplier{client: client})
	p.UseNodeEgress("image", nil, nil)
	p.UseVPCDNS("coredns", "tools", "198.18.0.53", nil)
	p.UseVPCDNSLookup(func(context.Context, string) (string, error) { return d.PrivateIP, nil })
	records := []domain.DNSRecord{{Name: "web", Address: "10.0.0.5"}}
	// writes applies the server and returns what that wrote.
	writes := func() []string {
		t.Helper()
		client.ClearActions()
		if err := p.ApplyVPCDNS(ctx, d, records); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, a := range client.Actions() {
			if !slices.Contains([]string{"get", "list"}, a.GetVerb()) {
				out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
			}
		}
		return out
	}
	want := func(what string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: wrote %q, want %q", what, got, want)
		}
	}
	if got := writes(); len(got) == 0 {
		t.Fatal("wrote nothing at first")
	}

	// What the cluster adds does not count.
	servers := client.Resource(deployments).Namespace("fjord-vms")
	name := vpcDNSName(d.Network.OVNVPCName)
	patch := func(raw string) {
		t.Helper()
		if _, err := servers.Patch(ctx, name, types.MergePatchType, []byte(raw), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	patch(`{"metadata":{"annotations":{"deployment.kubernetes.io/revision":"1"}},"spec":{"progressDeadlineSeconds":600},"status":{"replicas":1}}`)
	want("nothing new", writes())

	records = append(records, domain.DNSRecord{Name: "db", Address: "10.0.0.6"})
	want("another record", writes(), "create configmaps", "update configmaps", "patch pods")

	patch(`{"spec":{"replicas":0}}`)
	want("changed by hand", writes(), "create deployments", "update deployments")

	// As an earlier version wrote it, with something this one does not have.
	patch(`{"metadata":{"annotations":{"` + appliedHashAnnotation + `":"other"}}}`)
	want("another version's", writes(), "create deployments", "update deployments")
	want("and then nothing", writes())

	if err := servers.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	want("gone", writes(), "create deployments")

	if _, err := client.Resource(ovnVPCs).Patch(ctx, d.Network.OVNVPCName, types.MergePatchType, []byte(`{"spec":{"policyRoutes":null}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Resource(ovnSubnets).Patch(ctx, d.Subnet.OVNSubnetName, types.MergePatchType, []byte(`{"spec":{"excludeIps":["10.0.0.1"]}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	want("routes and addresses lost", writes(), "patch subnets", "patch vpcs")

	// One on its way out is not one that is as it should be.
	server, err := servers.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	server.SetDeletionTimestamp(&now)
	server.SetFinalizers([]string{"x"})
	if _, err := servers.Update(ctx, server, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyVPCDNS(ctx, d, records); err == nil {
		t.Error("took a server that is being deleted for a good one")
	}
}
