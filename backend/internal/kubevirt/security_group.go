package kubevirt

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	vmIDLabel      = "fjord-cloud.io/vm-id"
	// loadBalancerGroupManager is managedByLabel on load balancers' groups. Versions from before load balancers
	// delete the "fjord" groups they do not know when they start, so after a rollback the load balancers would
	// be open to everyone.
	loadBalancerGroupManager = "fjord-load-balancer"
	// securityGroupSelector finds the users' groups and the load balancers'.
	securityGroupSelector = managedByLabel + " in (fjord, " + loadBalancerGroupManager + ")"
	workerIDLabel         = "fjord-cloud.io/worker-id"
)

// BuildSecurityGroupResource builds a group's kube-ovn SecurityGroup. Every rule allows, so they all have the
// same priority. A VM with a group has everything else dropped, in both directions.
func BuildSecurityGroupResource(group domain.SecurityGroupDetail) map[string]any {
	ingress, egress := []any{}, []any{}
	for _, r := range group.Rules {
		rule := map[string]any{"ipVersion": "ipv4", "priority": groupRulePriority, "policy": "allow", "protocol": r.Protocol}
		if r.RemoteCIDR != nil {
			rule["remoteType"], rule["remoteAddress"] = "address", *r.RemoteCIDR
		} else {
			rule["remoteType"], rule["remoteSecurityGroup"] = "securityGroup", r.RemoteGroupOVNName
		}
		if r.PortMin != nil && r.PortMax != nil {
			rule["portRangeMin"], rule["portRangeMax"] = int64(*r.PortMin), int64(*r.PortMax)
		}
		if r.Direction == "inbound" {
			ingress = append(ingress, rule)
		} else {
			egress = append(egress, rule)
		}
	}
	manager := "fjord"
	if group.OfLoadBalancer {
		manager = loadBalancerGroupManager
	}
	resource := securityGroupReference(group.OVNName)
	resource["metadata"].(map[string]any)["labels"] = map[string]any{
		managedByLabel:                     manager,
		"fjord-cloud.io/project":           group.ProjectID,
		"fjord-cloud.io/security-group-id": group.ID,
	}
	resource["spec"] = map[string]any{"ingressRules": ingress, "egressRules": egress}
	return resource
}

func securityGroupReference(name string) map[string]any {
	return map[string]any{"apiVersion": "kubeovn.io/v1", "kind": "SecurityGroup", "metadata": map[string]any{"name": name}}
}

// securityGroupAnnotations is the metadata that attaches groups to a VM's port on a subnet. It also turns on
// kube-ovn's port security, which drops what the VM sends or gets with a MAC or IP address other than its own:
// rules go by address, so a VM that took another's would pass for it. No groups gives nulls, which remove the
// annotations in a merge patch. guard adds the network guard's groups, which leave port security as it is.
func securityGroupAnnotations(namespace string, subnet domain.Subnet, groups []domain.SecurityGroupRef, guard bool) map[string]any {
	var value, portSecurity any
	if names := attachedGroups(subnet, groups, guard); len(names) > 0 {
		value = strings.Join(names, ",")
	}
	if len(groups) > 0 {
		portSecurity = "true"
	}
	prefix := nadProvider(namespace, subnet) + ".kubernetes.io/"
	return map[string]any{"annotations": map[string]any{prefix + "security_groups": value, prefix + "port_security": portSecurity}}
}

// SecurityGroupDrift compares groups, and the groups VMs have, with the cluster. It only reads. A VM that is not in
// the cluster is left out, as it is being made or deleted. One without groups, which is a Kubernetes worker or from
// before groups, should have the network guard's, but only once kube-ovn has made the one that opens its port.
func (p *NetworkProvisioner) SecurityGroupDrift(ctx context.Context, groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
	drift := domain.SecurityGroupDrift{Groups: map[string]bool{}, VMs: map[string]bool{}}
	if p == nil || p.applier == nil {
		return drift, errors.New("network applier is not configured")
	}
	existing, err := p.applier.SecurityGroups(ctx)
	if err != nil {
		return drift, fmt.Errorf("list security groups: %w", err)
	}
	for _, group := range groups {
		if !sameGroup(existing[group.OVNName], BuildSecurityGroupResource(group)) {
			drift.Groups[group.OVNName] = true
		} else if !groupUpToDate(existing[group.OVNName]) {
			drift.Pending = append(drift.Pending, group.OVNName)
		}
	}
	if p.networkGuardOn() {
		guards, err := p.networkGuards(ctx)
		if err != nil {
			return drift, err
		}
		for _, guard := range guards {
			name := guard["metadata"].(map[string]any)["name"].(string)
			if !sameGroup(existing[name], guard) || !groupUpToDate(existing[name]) {
				drift.Pending = append(drift.Pending, name)
			}
		}
	}
	if len(vms) > 0 {
		opened := p.networkGuardOn() && groupHandled(existing[networkGuardOpenGroup])
		annotations, err := p.applier.VMAnnotations(ctx, p.namespace)
		if err != nil {
			return drift, fmt.Errorf("list virtual machines: %w", err)
		}
		for _, vm := range vms {
			if len(vm.Groups) == 0 && !opened {
				if p.networkGuardOn() && len(annotations[vm.VM.ID]) > 0 {
					drift.Pending = append(drift.Pending, "the port of "+vm.VM.ID)
				}
				continue
			}
			names, portSecurity := attachedGroups(vm.Subnet, vm.Groups, p.networkGuardOn()), ""
			if len(vm.Groups) > 0 {
				portSecurity = "true"
			}
			prefix := nadProvider(p.namespace, vm.Subnet) + ".kubernetes.io/"
			for _, on := range annotations[vm.VM.ID] {
				if on[prefix+"port_security"] != portSecurity || !sameNames(strings.Split(on[prefix+"security_groups"], ","), names) {
					drift.VMs[vm.VM.ID] = true
				}
			}
		}
	}
	return drift, nil
}

// SecurityGroupState is a kube-ovn SecurityGroup in the cluster. One that is not there has no Spec.
type SecurityGroupState struct {
	Labels       map[string]string
	Spec, Status map[string]any
}

// sameGroup says whether a group in the cluster is as resource has it. Labels that others added do not count.
func sameGroup(group SecurityGroupState, resource map[string]any) bool {
	if group.Spec == nil {
		return false
	}
	for key, value := range resource["metadata"].(map[string]any)["labels"].(map[string]any) {
		if group.Labels[key] != value {
			return false
		}
	}
	// We set nothing but the rules, so that anything else, such as allowSameGroupTraffic, is somebody's change.
	for key, value := range group.Spec {
		if key != "ingressRules" && key != "egressRules" && value != nil && !reflect.ValueOf(value).IsZero() {
			return false
		}
	}
	want := resource["spec"].(map[string]any)
	return sameRules(group.Spec["ingressRules"], want["ingressRules"]) && sameRules(group.Spec["egressRules"], want["egressRules"])
}

// groupUpToDate says whether kube-ovn is done with a group as it is now. groupHandled can still be about the rules
// before the last change.
func groupUpToDate(group SecurityGroupState) bool {
	return groupHandled(group) && group.Status["ingressMd5"] == rulesHash(group.Spec["ingressRules"]) && group.Status["egressMd5"] == rulesHash(group.Spec["egressRules"])
}

// rulesHash is what kube-ovn (v1.16) puts in a group's status for its rules: the MD5 of the fields of its
// SecurityGroupRule by name, as github.com/cnf/structhash writes them. If a later version has other fields, no group is
// up to date for us.
func rulesHash(rules any) string {
	list, _ := rules.([]any)
	out := make([]string, len(list))
	for i, rule := range list {
		r, _ := rule.(map[string]any)
		text := func(key string) string { s, _ := r[key].(string); return `"` + s + `"` }
		number := func(key string) string { n, _ := r[key].(int64); return strconv.FormatInt(n, 10) }
		out[i] = "{IPVersion:" + text("ipVersion") + ",LocalAddress:" + text("localAddress") + ",Policy:" + text("policy") +
			",PortRangeMax:" + number("portRangeMax") + ",PortRangeMin:" + number("portRangeMin") + ",Priority:" + number("priority") +
			",Protocol:" + text("protocol") + ",RemoteAddress:" + text("remoteAddress") + ",RemoteSecurityGroup:" + text("remoteSecurityGroup") +
			",RemoteType:" + text("remoteType") + ",SourcePortRangeMax:" + number("sourcePortRangeMax") + ",SourcePortRangeMin:" + number("sourcePortRangeMin") + "}"
	}
	sum := md5.Sum([]byte("[" + strings.Join(out, ",") + "]"))
	return hex.EncodeToString(sum[:])
}

// sameRules says whether two lists have the same rules. Their order means nothing, and writing a group only for that
// would have kube-ovn take its rules away for a moment.
func sameRules(a, b any) bool {
	lines := func(rules any) []string {
		list, _ := rules.([]any)
		out := make([]string, len(list))
		for i, rule := range list {
			raw, _ := json.Marshal(rule) // sorts the keys
			out[i] = string(raw)
		}
		return out
	}
	return sameNames(lines(a), lines(b))
}

func sameNames(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// ApplySecurityGroup writes both halves of a group at once, for one that no port has yet, or one that is to be closed.
func (p *NetworkProvisioner) ApplySecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	return errors.Join(p.applier.Apply(ctx, BuildSecurityGroupResource(group.Twin())), p.applier.Apply(ctx, BuildSecurityGroupResource(group)))
}

// ChangeSecurityGroup writes the halves of a group one after the other and returns when the network is done with both.
// ErrSecurityGroupPending says that it is not, and that the second half may not be written. After
// ErrSecurityGroupHalfWritten only the twin is, and after any other error neither.
func (p *NetworkProvisioner) ChangeSecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	waited, err := p.changeHalf(ctx, group.Twin())
	if err != nil {
		return err
	}
	if waited && !sleep(ctx, p.groupPause) {
		return domain.ErrSecurityGroupPending
	}
	if _, err := p.changeHalf(ctx, group); err != nil && !errors.Is(err, domain.ErrSecurityGroupPending) {
		return fmt.Errorf("%w: %w", domain.ErrSecurityGroupHalfWritten, err)
	} else if err != nil {
		return err
	}
	return nil
}

// changeHalf writes one half unless it is there already, and waits until the network is done with it. waited is false
// when there was nothing to wait for: a half that is new has no ports.
func (p *NetworkProvisioner) changeHalf(ctx context.Context, half domain.SecurityGroupDetail) (waited bool, err error) {
	spec, status, err := p.applier.SecurityGroup(ctx, half.OVNName)
	if err != nil {
		return false, fmt.Errorf("read: %w", err)
	}
	if applied(spec, status, half) {
		return false, nil
	}
	handled := func(ctx context.Context) (bool, error) {
		spec, status, err := p.applier.SecurityGroup(ctx, half.OVNName)
		return err == nil && (spec == nil || applied(spec, status, half)), err
	}
	if !hasRules(spec, half) {
		if handled, err = p.ReplaceSecurityGroup(ctx, half); err != nil {
			return false, err
		}
	}
	if handled == nil || readonly.On() { // in read-only mode nothing was written, so nothing would come
		return false, nil
	}
	for {
		if done, err := handled(ctx); err == nil && done {
			return true, nil
		}
		if !sleep(ctx, p.groupPoll) {
			return true, domain.ErrSecurityGroupPending
		}
	}
}

// sleep says whether d passed before ctx ended.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// SecurityGroupApplied says whether the network has both halves of a group as given.
func (p *NetworkProvisioner) SecurityGroupApplied(ctx context.Context, group domain.SecurityGroupDetail) (bool, error) {
	if p == nil || p.applier == nil {
		return false, errors.New("network applier is not configured")
	}
	for _, half := range []domain.SecurityGroupDetail{group.Twin(), group} {
		spec, status, err := p.applier.SecurityGroup(ctx, half.OVNName)
		if err != nil || !applied(spec, status, half) {
			return false, err
		}
	}
	return true, nil
}

func hasRules(spec map[string]any, group domain.SecurityGroupDetail) bool {
	want := BuildSecurityGroupResource(group)["spec"].(map[string]any)
	return spec != nil && sameRules(spec["ingressRules"], want["ingressRules"]) && sameRules(spec["egressRules"], want["egressRules"])
}

func applied(spec, status map[string]any, group domain.SecurityGroupDetail) bool {
	return hasRules(spec, group) && groupUpToDate(SecurityGroupState{Spec: spec, Status: status})
}

// ReplaceSecurityGroup writes one half of a group that ports may have. kube-ovn takes all of its rules away before it
// makes the new ones, so groups should be replaced one by one: handled says whether kube-ovn is done with this one. It
// is nil for a group that was not there.
func (p *NetworkProvisioner) ReplaceSecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) (handled func(context.Context) (bool, error), err error) {
	if p == nil || p.applier == nil {
		return nil, errors.New("network applier is not configured")
	}
	spec, before, err := p.applier.SecurityGroup(ctx, group.OVNName)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if err := p.applier.Apply(ctx, BuildSecurityGroupResource(group)); err != nil || spec == nil {
		return nil, err
	}
	// The hash of a side's rules, which kube-ovn writes when it is done with that side.
	var changed []string
	want := BuildSecurityGroupResource(group)["spec"].(map[string]any)
	for rules, hash := range map[string]string{"ingressRules": "ingressMd5", "egressRules": "egressMd5"} {
		if !sameRules(spec[rules], want[rules]) {
			changed = append(changed, hash)
		}
	}
	return func(ctx context.Context) (bool, error) {
		spec, status, err := p.applier.SecurityGroup(ctx, group.OVNName)
		if err != nil || spec == nil { // deleted since
			return err == nil, err
		}
		return groupHandled(SecurityGroupState{Spec: spec, Status: status}) && !slices.ContainsFunc(changed, func(hash string) bool { return status[hash] == before[hash] }), nil
	}, nil
}

// onlyPriorityDiffers says whether a group in the cluster allows what resource does, at another priority.
func onlyPriorityDiffers(spec, resource map[string]any) bool {
	without := func(rules any) []any {
		list, _ := rules.([]any)
		out := make([]any, len(list))
		for i, rule := range list {
			r, _ := rule.(map[string]any)
			r = maps.Clone(r)
			delete(r, "priority")
			out[i] = r
		}
		return out
	}
	want := resource["spec"].(map[string]any)
	return spec != nil && sameRules(without(spec["ingressRules"]), without(want["ingressRules"])) && sameRules(without(spec["egressRules"]), without(want["egressRules"]))
}

func (p *NetworkProvisioner) DeleteSecurityGroup(ctx context.Context, group domain.SecurityGroup) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	return errors.Join(p.applier.Delete(ctx, securityGroupReference(group.OVNName)), p.applier.Delete(ctx, securityGroupReference(domain.TwinGroup(group.OVNName))))
}

// SetVirtualMachineSecurityGroups replaces the groups of a VM without restarting it. KubeVirt copies
// annotations from the VM to its instance and from there to the launcher pod only when it creates them, and
// kube-ovn reads the pod, so all three are patched. The VM goes first: a pod created in between then already
// has the new groups.
func (p *NetworkProvisioner) SetVirtualMachineSecurityGroups(ctx context.Context, vm domain.VirtualMachine, subnet domain.Subnet, groups []domain.SecurityGroupRef) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	metadata := securityGroupAnnotations(p.namespace, subnet, groups, p.networkGuardOn())
	if err := p.applier.Patch(ctx, map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]any{"name": vm.ID, "namespace": p.namespace},
		"spec":       map[string]any{"template": map[string]any{"metadata": metadata}},
	}); err != nil {
		return fmt.Errorf("patch vm: %w", err)
	}
	if err := p.applier.Patch(ctx, map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachineInstance",
		"metadata":   map[string]any{"name": vm.ID, "namespace": p.namespace, "annotations": metadata["annotations"]},
	}); err != nil && !apierrors.IsNotFound(err) { // a VM that is off has no instance
		return fmt.Errorf("patch vm instance: %w", err)
	}
	labels := []string{vmIDLabel}
	if len(groups) == 0 && p.networkGuardOn() { // a worker has only the guard's
		labels = append(labels, workerIDLabel)
	}
	for _, label := range labels {
		if err := p.applier.PatchPods(ctx, p.namespace, label+"="+vm.ID, map[string]any{"metadata": metadata}); err != nil {
			return fmt.Errorf("patch launcher pod: %w", err)
		}
	}
	return nil
}

// SyncSecurityGroups writes the groups list returns that the cluster does not have, and deletes Fjord Cloud's groups it
// does not return. One that differs is left to SecurityGroupSync, see ReplaceSecurityGroup. It goes on after a failure
// and returns all of them, but does nothing when either side cannot be read. The cluster is listed before the database: a
// group is saved before it is written to the cluster, so one created meanwhile is not taken for a leftover.
func (p *NetworkProvisioner) SyncSecurityGroups(ctx context.Context, list func(ctx context.Context) ([]domain.SecurityGroupDetail, error)) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	existing, err := p.applier.ListSecurityGroups(ctx)
	if err != nil {
		return fmt.Errorf("list security groups: %w", err)
	}
	groups, err := list(ctx)
	if err != nil {
		return err
	}
	var errs []error
	known := map[string]bool{}
	for _, group := range groups {
		known[group.OVNName] = true
		if slices.Contains(existing, group.OVNName) {
			continue
		}
		if err := p.applier.Apply(ctx, BuildSecurityGroupResource(group)); err != nil {
			errs = append(errs, fmt.Errorf("apply %s: %w", group.OVNName, err))
		}
	}
	for _, name := range existing {
		if known[name] {
			continue
		}
		if err := p.applier.Delete(ctx, securityGroupReference(name)); err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
