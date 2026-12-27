package kubevirt

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// groupCluster is a cluster with kube-ovn, which is done with a group when it is asked for the lateth time after a write.
type groupCluster struct {
	recordingApplier
	late  int
	asked map[string]int
	fail  func(name string) error
}

func newGroupCluster(groups ...domain.SecurityGroupDetail) *groupCluster {
	c := &groupCluster{asked: map[string]int{}}
	c.groupSpecs, c.groupStatus = map[string]map[string]any{}, map[string]map[string]any{}
	for _, g := range groups {
		c.groupSpecs[g.OVNName] = BuildSecurityGroupResource(g)["spec"].(map[string]any)
		c.done(g.OVNName)
	}
	return c
}

func (c *groupCluster) done(name string) {
	c.groupStatus[name] = map[string]any{"portGroup": "ovn.sg." + name, "ingressLastSyncSuccess": true, "egressLastSyncSuccess": true,
		"ingressMd5": rulesHash(c.groupSpecs[name]["ingressRules"]), "egressMd5": rulesHash(c.groupSpecs[name]["egressRules"])}
}

func (c *groupCluster) SecurityGroup(ctx context.Context, name string) (map[string]any, map[string]any, error) {
	if c.asked[name]++; c.groupSpecs[name] != nil && c.asked[name] > c.late {
		c.done(name)
	}
	return c.recordingApplier.SecurityGroup(ctx, name)
}

func (c *groupCluster) Apply(ctx context.Context, resource map[string]any) error {
	if resource["kind"] != "SecurityGroup" {
		return c.recordingApplier.Apply(ctx, resource)
	}
	name := resource["metadata"].(map[string]any)["name"].(string)
	if c.fail != nil {
		if err := c.fail(name); err != nil {
			return err
		}
	}
	// The other half of the pair must be whole while this one is written.
	if other := strings.TrimSuffix(name, "-b"); other == name {
		c.calls = append(c.calls, "twin whole: "+map[bool]string{true: "yes", false: "no"}[c.whole(name+"-b")])
	}
	c.groupSpecs[name], c.asked[name] = resource["spec"].(map[string]any), 0
	return c.recordingApplier.Apply(ctx, resource)
}

func (c *groupCluster) whole(name string) bool {
	return groupUpToDate(SecurityGroupState{Spec: c.groupSpecs[name], Status: c.groupStatus[name]})
}

func twinTestGroup(ports ...int) domain.SecurityGroupDetail {
	g := domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: "sg-web", OVNName: "web"}}
	for _, port := range ports {
		g.Rules = append(g.Rules, domain.SecurityGroupRule{Direction: "inbound", Protocol: "tcp", PortMin: ptr(port), PortMax: ptr(port), RemoteCIDR: ptr("0.0.0.0/0")})
	}
	return g
}

func quickPairs(applier Applier) *NetworkProvisioner {
	p := NewNetworkProvisioner("ns", "", applier)
	p.groupPause, p.groupPoll = time.Millisecond, time.Millisecond
	return p
}

func TestChangeSecurityGroupWritesOneHalfAtATime(t *testing.T) {
	old, changed := twinTestGroup(22, 80), twinTestGroup(22)
	cluster := newGroupCluster(old, old.Twin())
	cluster.late = 3
	if err := quickPairs(cluster).ChangeSecurityGroup(context.Background(), changed); err != nil {
		t.Fatal(err)
	}
	if want := []string{"apply SecurityGroup/web-b", "twin whole: yes", "apply SecurityGroup/web"}; !reflect.DeepEqual(cluster.calls, want) {
		t.Errorf("did %q, want %q", cluster.calls, want)
	}
	if !cluster.whole("web") || !cluster.whole("web-b") {
		t.Error("answered before the network had both")
	}
	cluster.calls = nil
	if err := quickPairs(cluster).ChangeSecurityGroup(context.Background(), changed); err != nil || len(cluster.calls) != 0 {
		t.Errorf("wrote what is there already: %q, %v", cluster.calls, err)
	}
}

func TestChangeSecurityGroupLeavesTheSecondHalfWhileTheFirstIsNotDone(t *testing.T) {
	old := twinTestGroup(22, 80)
	cluster := newGroupCluster(old, old.Twin())
	cluster.late = 1 << 30
	p := quickPairs(cluster)
	for range 2 { // also when the first half is written already
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		err := p.ChangeSecurityGroup(ctx, twinTestGroup(22))
		cancel()
		if !errors.Is(err, domain.ErrSecurityGroupPending) {
			t.Fatalf("got %v", err)
		}
	}
	if want := []string{"apply SecurityGroup/web-b"}; !reflect.DeepEqual(cluster.calls, want) {
		t.Errorf("did %q, want %q", cluster.calls, want)
	}
}

func TestChangeSecurityGroupSaysWhenOnlyOneHalfIsWritten(t *testing.T) {
	old := twinTestGroup(22, 80)
	cluster := newGroupCluster(old, old.Twin())
	p := quickPairs(cluster)
	down := errors.New("down")
	cluster.fail = func(name string) error { return map[string]error{"web": down}[name] }
	if err := p.ChangeSecurityGroup(context.Background(), twinTestGroup(22)); !errors.Is(err, domain.ErrSecurityGroupHalfWritten) || !errors.Is(err, down) {
		t.Errorf("the second half failed: %v", err)
	}
	cluster.fail = func(string) error { return down }
	if err := p.ChangeSecurityGroup(context.Background(), twinTestGroup(443)); errors.Is(err, domain.ErrSecurityGroupHalfWritten) || !errors.Is(err, down) {
		t.Errorf("the first half failed: %v", err)
	}
}

func TestSecurityGroupApplied(t *testing.T) {
	ctx, group := context.Background(), twinTestGroup(22)
	for what, x := range map[string]struct {
		cluster *groupCluster
		want    bool
	}{
		"both":          {newGroupCluster(group, group.Twin()), true},
		"no twin":       {newGroupCluster(group), false},
		"twin differs":  {newGroupCluster(group, twinTestGroup(80).Twin()), false},
		"group differs": {newGroupCluster(twinTestGroup(80), group.Twin()), false},
	} {
		if got, err := quickPairs(x.cluster).SecurityGroupApplied(ctx, group); err != nil || got != x.want {
			t.Errorf("%s: %v %v", what, got, err)
		}
	}
	behind := newGroupCluster(group, group.Twin())
	behind.late = 1 << 30
	behind.groupStatus["web"]["ingressMd5"] = "of the rules before"
	if got, err := quickPairs(behind).SecurityGroupApplied(ctx, group); err != nil || got {
		t.Errorf("kube-ovn is behind: %v %v", got, err)
	}
}

func TestBothHalvesAreCreatedAndDeleted(t *testing.T) {
	applier := &recordingApplier{}
	p := quickPairs(applier)
	group := twinTestGroup(22)
	if err := errors.Join(p.ApplySecurityGroup(context.Background(), group), p.DeleteSecurityGroup(context.Background(), group.SecurityGroup)); err != nil {
		t.Fatal(err)
	}
	want := []string{"apply SecurityGroup/web-b", "apply SecurityGroup/web", "delete SecurityGroup/web", "delete SecurityGroup/web-b"}
	if !reflect.DeepEqual(applier.calls, want) {
		t.Errorf("did %q, want %q", applier.calls, want)
	}
	// Alike in all but the name, also in who made it, so that a version without twins clears them away.
	one, other := applier.resources[0], applier.resources[1]
	if !reflect.DeepEqual(one["spec"], other["spec"]) || !reflect.DeepEqual(one["metadata"].(map[string]any)["labels"], other["metadata"].(map[string]any)["labels"]) {
		t.Errorf("%v\n%v", one, other)
	}
}

// A change in the deployment would restart every load balancer.
func TestLoadBalancerDeploymentDoesNotNameTheTwin(t *testing.T) {
	lb, subnet := testLoadBalancer(), lbSubnet("private")
	applier := &recordingApplier{}
	if err := lbProvisioner(applier).ApplyLoadBalancer(context.Background(), lb, subnet, "vpc"); err != nil {
		t.Fatal(err)
	}
	key := nadProvider("fjord-vms", subnet) + ".kubernetes.io/security_groups"
	for _, resource := range applier.resources {
		if resource["kind"] == "Deployment" {
			template := resource["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
			if template[key] != lb.OVNName {
				t.Errorf("deployment: %v", template[key])
			}
		}
	}
	pod := applier.patchedPods[len(applier.patchedPods)-1].patch["metadata"].(map[string]any)["annotations"].(map[string]any)
	if pod[key] != lb.OVNName+","+lb.OVNName+"-b" {
		t.Errorf("pod: %v", pod[key])
	}
}
