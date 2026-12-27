package kubevirt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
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
)

// BuildSecurityGroupResource builds a group's kube-ovn SecurityGroup. Every rule allows, so they all have the
// same priority. A VM with a group has everything else dropped, in both directions.
func BuildSecurityGroupResource(group domain.SecurityGroupDetail) map[string]any {
	ingress, egress := []any{}, []any{}
	for _, r := range group.Rules {
		rule := map[string]any{"ipVersion": "ipv4", "priority": int64(1), "policy": "allow", "protocol": r.Protocol}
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
// annotations in a merge patch.
func securityGroupAnnotations(namespace string, subnet domain.Subnet, groups []domain.SecurityGroupRef) map[string]any {
	var value, portSecurity any
	if len(groups) > 0 {
		value, portSecurity = strings.Join(groupNames(groups), ","), "true"
	}
	prefix := nadProvider(namespace, subnet) + ".kubernetes.io/"
	return map[string]any{"annotations": map[string]any{prefix + "security_groups": value, prefix + "port_security": portSecurity}}
}

// SecurityGroupDrift compares groups, and the groups VMs have, with the cluster. It only reads. A VM that is not in
// the cluster is left out, as it is being made or deleted, and one without groups, which is from before groups.
func (p *NetworkProvisioner) SecurityGroupDrift(ctx context.Context, groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
	drift := domain.SecurityGroupDrift{Groups: map[string]bool{}, VMs: map[string]bool{}}
	if p == nil || p.applier == nil {
		return drift, errors.New("network applier is not configured")
	}
	if len(groups) > 0 {
		specs, err := p.applier.SecurityGroupSpecs(ctx)
		if err != nil {
			return drift, fmt.Errorf("list security groups: %w", err)
		}
		for _, group := range groups {
			want := BuildSecurityGroupResource(group)["spec"].(map[string]any)
			got := specs[group.OVNName]
			if got == nil || !sameRules(got["ingressRules"], want["ingressRules"]) || !sameRules(got["egressRules"], want["egressRules"]) {
				drift.Groups[group.OVNName] = true
			}
		}
	}
	if len(vms) > 0 {
		annotations, err := p.applier.VMAnnotations(ctx, p.namespace)
		if err != nil {
			return drift, fmt.Errorf("list virtual machines: %w", err)
		}
		for _, vm := range vms {
			names := groupNames(vm.Groups)
			prefix := nadProvider(p.namespace, vm.Subnet) + ".kubernetes.io/"
			for _, on := range annotations[vm.VM.ID] {
				if len(names) > 0 && (on[prefix+"port_security"] != "true" || !sameNames(strings.Split(on[prefix+"security_groups"], ","), names)) {
					drift.VMs[vm.VM.ID] = true
				}
			}
		}
	}
	return drift, nil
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

func groupNames(groups []domain.SecurityGroupRef) []string {
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.OVNName
	}
	return names
}

// ApplySecurityGroup writes a group and all of its rules to the cluster.
func (p *NetworkProvisioner) ApplySecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	return p.applier.Apply(ctx, BuildSecurityGroupResource(group))
}

func (p *NetworkProvisioner) DeleteSecurityGroup(ctx context.Context, group domain.SecurityGroup) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	return p.applier.Delete(ctx, securityGroupReference(group.OVNName))
}

// SetVirtualMachineSecurityGroups replaces the groups of a VM without restarting it. KubeVirt copies
// annotations from the VM to its instance and from there to the launcher pod only when it creates them, and
// kube-ovn reads the pod, so all three are patched. The VM goes first: a pod created in between then already
// has the new groups.
func (p *NetworkProvisioner) SetVirtualMachineSecurityGroups(ctx context.Context, vm domain.VirtualMachine, subnet domain.Subnet, groups []domain.SecurityGroupRef) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	metadata := securityGroupAnnotations(p.namespace, subnet, groups)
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
	if err := p.applier.PatchPods(ctx, p.namespace, vmIDLabel+"="+vm.ID, map[string]any{"metadata": metadata}); err != nil {
		return fmt.Errorf("patch launcher pod: %w", err)
	}
	return nil
}

// SyncSecurityGroups writes every group list returns to the cluster and deletes Fjord Cloud's groups it does not
// return. It goes on after a failure and returns all of them. The cluster is listed before the database: a
// group is saved before it is written to the cluster, so one created meanwhile is not taken for a leftover.
func (p *NetworkProvisioner) SyncSecurityGroups(ctx context.Context, list func(ctx context.Context) ([]domain.SecurityGroupDetail, error)) error {
	if p == nil || p.applier == nil {
		return errors.New("network applier is not configured")
	}
	existing, listErr := p.applier.ListSecurityGroups(ctx)
	groups, err := list(ctx)
	if err != nil {
		return err
	}
	errs := []error{listErr}
	known := map[string]bool{}
	for _, group := range groups {
		known[group.OVNName] = true
		if err := p.ApplySecurityGroup(ctx, group); err != nil {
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
