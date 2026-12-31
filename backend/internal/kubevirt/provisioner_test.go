package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type recordingApplier struct {
	resources        []map[string]any
	deletedResources []map[string]any
	patchedResources []map[string]any
	patchErr         error
	patchErrs        map[string]error // by kind
	deleteErrs       map[string]error // of Delete, by kind
	reservedIPs      []string         // of ReserveSubnetIPs, as "subnet address"
	patchedPods      []podPatch
	ensured          []map[string]any
	deleteErr        error           // fails DeleteAndWait
	subnetInUse      bool            // makes WaitSubnetUnused wait until its context ends
	unusedWaitCtxErr error           // the state of WaitSubnetUnused's context when it was called
	floatingIPs      []string        // what ListFloatingIPs returns
	usableIPs        map[string]bool // what UsableFloatingIPs returns
	securityGroups   []string        // what ListSecurityGroups returns
	runStrategies    []string
	restarted        []string
	stoppedNow       []string
	groupSpecs       map[string]map[string]any // what SecurityGroups returns, with the two below
	groupLabels      map[string]map[string]string
	groupStatus      map[string]map[string]any      // what SecurityGroup returns with them
	podAnnotations   map[string][]map[string]string // what PodAnnotations returns
	vmAnnotations    map[string][]map[string]string // what VMAnnotations returns
	subnetACLs       map[string][]any               // of SetSubnetACLs, by subnet
	subnetACLErr     error                          // fails SetSubnetACLs
	subnetProblem    string                         // what SetSubnetACLs says kube-ovn has against the subnet
	stopNowErr       error                          // fails StopVirtualMachineNow
	runStrategyErr   error                          // fails SetVirtualMachineRunStrategy
	calls            []string                       // every Apply, Patch, PatchPods, Delete and DeleteAndWait, in order
	// vm is the VirtualMachine MutateVirtualMachine edits; nil means the VM does not exist.
	vm map[string]any
	// existing are the objects List finds, and Create finds in its way.
	existing []map[string]any
	listErr  error // fails List
}

// Create makes resource, failing as the cluster would when one of its name is in existing.
func (a *recordingApplier) Create(_ context.Context, resource map[string]any) error {
	if err := forbidden("create", resource); err != nil {
		return err
	}
	a.called("create", resource)
	name := resource["metadata"].(map[string]any)["name"]
	for _, obj := range a.existing {
		if obj["kind"] == resource["kind"] && obj["metadata"].(map[string]any)["name"] == name {
			return fmt.Errorf("%s %s: %w", resource["kind"], name, domain.ErrDiskInTheWay)
		}
	}
	a.resources = append(a.resources, resource)
	a.existing = append(a.existing, resource)
	return nil
}

// List finds the existing objects of a kind whose labels match selector, given as key=value pairs.
func (a *recordingApplier) List(_ context.Context, apiVersion, kind, _ string, selector string) ([]map[string]any, error) {
	if err := forbidden("list", map[string]any{"apiVersion": apiVersion, "kind": kind}); err != nil {
		return nil, err
	}
	if a.listErr != nil {
		return nil, a.listErr
	}
	var out []map[string]any
	for _, obj := range a.existing {
		if obj["apiVersion"] != apiVersion || obj["kind"] != kind {
			continue
		}
		labels, _ := obj["metadata"].(map[string]any)["labels"].(map[string]any)
		match := true
		for _, pair := range strings.Split(selector, ",") {
			if pair == "" {
				continue
			}
			key, value, _ := strings.Cut(pair, "=")
			if labels[key] != value {
				match = false
			}
		}
		if match {
			out = append(out, obj)
		}
	}
	return out, nil
}

func (a *recordingApplier) MutateVirtualMachine(_ context.Context, _ string, _ string, mutate func(map[string]any) bool) error {
	if a.vm == nil {
		return ErrVirtualMachineNotFound
	}
	mutate(a.vm)
	return nil
}

func (a *recordingApplier) SecurityGroup(_ context.Context, name string) (spec, status map[string]any, err error) {
	return a.groupSpecs[name], a.groupStatus[name], nil
}

func (a *recordingApplier) PodAnnotations(context.Context, string, string) (map[string][]map[string]string, error) {
	return a.podAnnotations, nil
}

func (a *recordingApplier) called(verb string, resource map[string]any) {
	a.calls = append(a.calls, verb+" "+names([]map[string]any{resource})[0])
}

func (a *recordingApplier) Apply(_ context.Context, resource map[string]any) error {
	if err := forbidden("create", resource); err != nil {
		return err
	}
	a.called("apply", resource)
	a.resources = append(a.resources, resource)
	if resource["kind"] == "VirtualMachine" {
		resource["metadata"].(map[string]any)["uid"] = "vm-uid" // as the cluster does
	}
	return nil
}

func (a *recordingApplier) Ensure(_ context.Context, resource map[string]any) error {
	if err := forbidden("create", resource); err != nil {
		return err
	}
	a.ensured = append(a.ensured, resource)
	return nil
}

func (a *recordingApplier) DeleteAndWait(_ context.Context, resource map[string]any, _ time.Duration) error {
	if err := forbidden("delete", resource); err != nil {
		return err
	}
	if a.deleteErr != nil {
		return a.deleteErr
	}
	a.called("delete and wait", resource)
	a.deletedResources = append(a.deletedResources, resource)
	return nil
}

func (a *recordingApplier) WaitSubnetUnused(ctx context.Context, name string) error {
	a.calls = append(a.calls, "wait unused "+name)
	a.unusedWaitCtxErr = ctx.Err()
	if a.subnetInUse {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (a *recordingApplier) SetSubnetACLs(_ context.Context, name string, acls []any) (string, error) {
	if a.subnetACLs == nil {
		a.subnetACLs = map[string][]any{}
	}
	a.subnetACLs[name] = acls
	return a.subnetProblem, a.subnetACLErr
}

func (a *recordingApplier) UsableFloatingIPs(context.Context) (map[string]bool, error) {
	return a.usableIPs, nil
}

func (a *recordingApplier) ListFloatingIPs(context.Context) ([]string, error) {
	return a.floatingIPs, nil
}

func (a *recordingApplier) Delete(_ context.Context, resource map[string]any) error {
	if err := forbidden("delete", resource); err != nil {
		return err
	}
	a.called("delete", resource)
	if err := a.deleteErrs[resource["kind"].(string)]; err != nil {
		return err
	}
	a.deletedResources = append(a.deletedResources, resource)
	return nil
}

func (a *recordingApplier) Patch(_ context.Context, resource map[string]any) error {
	if err := forbidden("patch", resource); err != nil {
		return err
	}
	a.called("patch", resource)
	a.patchedResources = append(a.patchedResources, resource)
	if err := a.patchErrs[resource["kind"].(string)]; err != nil {
		return err
	}
	return a.patchErr
}

func (a *recordingApplier) ApplyIfDifferent(ctx context.Context, resource map[string]any) error {
	return a.Apply(ctx, resource)
}

func (a *recordingApplier) PatchIfDifferent(ctx context.Context, resource map[string]any) error {
	return a.Patch(ctx, resource)
}

func (a *recordingApplier) PatchVPCRoutes(ctx context.Context, patch map[string]any) error {
	return a.Patch(ctx, patch)
}

func (a *recordingApplier) ReserveSubnetIPs(_ context.Context, name string, ips []string) error {
	for _, ip := range ips {
		a.reservedIPs = append(a.reservedIPs, name+" "+ip)
	}
	return nil
}

func (a *recordingApplier) ReleaseSubnetIP(_ context.Context, name string, ip string) error {
	a.reservedIPs = slices.DeleteFunc(a.reservedIPs, func(r string) bool { return r == name+" "+ip })
	return nil
}

func (a *recordingApplier) SubnetIPState(context.Context, string, string) (available, used bool, err error) {
	return false, false, nil
}

type podPatch struct {
	selector string
	patch    map[string]any
}

func (a *recordingApplier) PatchPods(_ context.Context, _ string, selector string, patch map[string]any) error {
	a.calls = append(a.calls, "patch pods "+selector)
	a.patchedPods = append(a.patchedPods, podPatch{selector, patch})
	return nil
}

func (a *recordingApplier) ListSecurityGroups(context.Context) ([]string, error) {
	return a.securityGroups, nil
}

func (a *recordingApplier) SecurityGroups(context.Context) (map[string]SecurityGroupState, error) {
	groups := map[string]SecurityGroupState{}
	for name, spec := range a.groupSpecs {
		groups[name] = SecurityGroupState{Labels: a.groupLabels[name], Spec: spec, Status: a.groupStatus[name]}
	}
	return groups, nil
}

func (a *recordingApplier) VMAnnotations(context.Context, string) (map[string][]map[string]string, error) {
	return a.vmAnnotations, nil
}

func (a *recordingApplier) HaltVirtualMachine(ctx context.Context, namespace string, name string) error {
	return a.SetVirtualMachineRunStrategy(ctx, namespace, name, "Halted")
}

func (a *recordingApplier) SetVirtualMachineRunStrategy(_ context.Context, _ string, _ string, runStrategy string) error {
	a.runStrategies = append(a.runStrategies, runStrategy)
	a.calls = append(a.calls, "run strategy "+runStrategy)
	return a.runStrategyErr
}

func TestProvisionerAppliesDataVolumeThenVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{
			ID:            "platform-web-01",
			ProjectID:     "platform",
			Name:          "web-01",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			CPU:           2,
			MemoryBytes:   4 * 1024 * 1024 * 1024,
			RootDiskBytes: 20 * 1024 * 1024 * 1024,
		},
		Image: domain.Image{
			SourceURL: "https://example.invalid/cirros.img",
		},
	}

	if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
		t.Fatalf("create virtual machine: %v", err)
	}

	if len(applier.resources) != 2 {
		t.Fatalf("expected two applied resources, got %d", len(applier.resources))
	}
	if applier.resources[0]["kind"] != "DataVolume" {
		t.Fatalf("expected DataVolume first, got %#v", applier.resources[0]["kind"])
	}
	if applier.resources[1]["kind"] != "VirtualMachine" {
		t.Fatalf("expected VirtualMachine second, got %#v", applier.resources[1]["kind"])
	}
}

func TestProvisionerDeletesVirtualMachineThenDataVolume(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{
		ID:            "platform-portal-02",
		ProjectID:     "platform",
		Name:          "portal-02",
		ImageID:       "platform-cirros",
		MachineTypeID: "small",
	}

	if err := provisioner.DeleteVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("delete virtual machine: %v", err)
	}

	if len(applier.deletedResources) != 3 {
		t.Fatalf("expected the VM and its root disk's DataVolume and PVC, got %d", len(applier.deletedResources))
	}
	if applier.deletedResources[0]["kind"] != "VirtualMachine" {
		t.Fatalf("expected VirtualMachine deleted first, got %#v", applier.deletedResources[0]["kind"])
	}
	if applier.deletedResources[1]["kind"] != "DataVolume" {
		t.Fatalf("expected DataVolume deleted second, got %#v", applier.deletedResources[1]["kind"])
	}
	if applier.deletedResources[2]["kind"] != "PersistentVolumeClaim" {
		t.Fatalf("expected the root disk's PVC deleted last, got %#v", applier.deletedResources[2]["kind"])
	}
}

func TestProvisionerStartsAndStopsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{ID: "platform-portal-02", ProjectID: "platform"}

	if err := provisioner.StopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("stop virtual machine: %v", err)
	}
	if err := provisioner.StartVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("start virtual machine: %v", err)
	}
	if len(applier.runStrategies) != 2 || applier.runStrategies[0] != "Halted" || applier.runStrategies[1] != "Always" {
		t.Fatalf("unexpected run strategies: %#v", applier.runStrategies)
	}
}

func TestProvisionerSetsDNSOnlyForSubnetVMs(t *testing.T) {
	base := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
	}
	templateSpecOf := func(t *testing.T, plan domain.VirtualMachineProvisioningPlan) map[string]any {
		t.Helper()
		applier := &recordingApplier{}
		provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
		provisioner.SetSubnetDNSServers([]string{"10.0.0.2", "8.8.8.8"})
		if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
			t.Fatalf("create virtual machine: %v", err)
		}
		return applier.resources[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	}

	withSubnet := base
	withSubnet.Subnet = &domain.Subnet{ID: "platform-app-web", NADName: "fjord-net-platform-app-web"}
	spec := templateSpecOf(t, withSubnet)
	if spec["dnsPolicy"] != "None" {
		t.Fatalf("expected dnsPolicy None for a subnet VM, got %#v", spec["dnsPolicy"])
	}
	nameservers := spec["dnsConfig"].(map[string]any)["nameservers"].([]any)
	if len(nameservers) != 2 || nameservers[0] != "10.0.0.2" || nameservers[1] != "8.8.8.8" {
		t.Fatalf("unexpected nameservers: %#v", nameservers)
	}

	spec = templateSpecOf(t, base)
	if _, ok := spec["dnsPolicy"]; ok {
		t.Fatalf("pod-network VM must keep cluster DNS, got dnsPolicy %#v", spec["dnsPolicy"])
	}
}

func TestProvisionerKeepsClusterDNSWhenNoServersConfigured(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
		Subnet:         &domain.Subnet{ID: "platform-app-web", NADName: "fjord-net-platform-app-web"},
	}
	if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
		t.Fatalf("create virtual machine: %v", err)
	}
	spec := applier.resources[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if _, ok := spec["dnsConfig"]; ok {
		t.Fatalf("expected no dnsConfig without configured servers, got %#v", spec["dnsConfig"])
	}
}

func TestProvisionerUsesConfiguredDiskAccessMode(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
	}
	accessModes := func(t *testing.T, configure func(*Provisioner)) []any {
		t.Helper()
		applier := &recordingApplier{}
		provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
		configure(provisioner)
		if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
			t.Fatalf("create virtual machine: %v", err)
		}
		return applier.resources[0]["spec"].(map[string]any)["pvc"].(map[string]any)["accessModes"].([]any)
	}

	if modes := accessModes(t, func(*Provisioner) {}); len(modes) != 1 || modes[0] != "ReadWriteOnce" {
		t.Fatalf("expected the ReadWriteOnce default, got %#v", modes)
	}
	modes := accessModes(t, func(p *Provisioner) { p.SetDiskAccessMode("ReadWriteMany") })
	if len(modes) != 1 || modes[0] != "ReadWriteMany" {
		t.Fatalf("expected ReadWriteMany, got %#v", modes)
	}
}

func (a *recordingApplier) RestartVirtualMachine(_ context.Context, _ string, name string) error {
	a.restarted = append(a.restarted, name)
	return nil
}

func TestProvisionerRestartsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	if err := provisioner.RestartVirtualMachine(context.Background(), domain.VirtualMachine{ID: "platform-web-01"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(applier.restarted) != 1 || applier.restarted[0] != "platform-web-01" {
		t.Fatalf("expected a restart of platform-web-01, got %#v", applier.restarted)
	}
}

// The Secret comes after the VM that owns it, so the cluster deletes it with the VM. The VM's pod waits for it.
func TestProvisionerGivesTheFirstBootSecretToItsVM(t *testing.T) {
	applier := &recordingApplier{}
	err := NewProvisioner("fjord-vms", "s", applier).CreateVirtualMachine(context.Background(), domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01"},
		CloudInit:      &domain.CloudInitConfig{Username: "dev", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(applier.resources) != 3 || applier.resources[2]["kind"] != "Secret" {
		t.Fatalf("expected DataVolume, VirtualMachine and Secret, got %v", applier.calls)
	}
	owners, _ := applier.resources[2]["metadata"].(map[string]any)["ownerReferences"].([]any)
	if len(owners) != 1 {
		t.Fatalf("owners: %v", owners)
	}
	owner := owners[0].(map[string]any)
	if owner["kind"] != "VirtualMachine" || owner["apiVersion"] != "kubevirt.io/v1" || owner["name"] != "platform-web-01" || owner["uid"] != "vm-uid" {
		t.Errorf("owner: %v", owner)
	}
}

func (a *recordingApplier) StopVirtualMachineNow(_ context.Context, _ string, name string) error {
	a.calls = append(a.calls, "stop now "+name)
	a.stoppedNow = append(a.stoppedNow, name)
	return a.stopNowErr
}

func TestProvisionerForceStopsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{ID: "platform-win-01"}
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("force stop: %v", err)
	}
	// Halted first, so the VM does not start again once its instance is gone.
	if want := []string{"run strategy Halted", "stop now platform-win-01"}; fmt.Sprint(applier.calls) != fmt.Sprint(want) {
		t.Fatalf("expected Halted then a stop with no grace, got %v", applier.calls)
	}

	// An instance already gone, or ended, which KubeVirt refuses to stop, is what a force stop wants. Halted is
	// written still: under another run strategy KubeVirt would start a new instance in place of an ended one.
	applier.calls = nil
	applier.stopNowErr = fmt.Errorf("stop: %w", ErrVirtualMachineNotRunning)
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("a VM already off should not fail, got %v", err)
	}
	if want := []string{"run strategy Halted", "stop now platform-win-01"}; fmt.Sprint(applier.calls) != fmt.Sprint(want) {
		t.Fatalf("a VM already off: %v, want %v", applier.calls, want)
	}
	// A VM being deleted may have gone from the cluster meanwhile.
	gone := apierrors.NewNotFound(schema.GroupResource{Group: "kubevirt.io", Resource: "virtualmachines"}, vm.ID)
	applier.runStrategyErr, applier.stopNowErr = gone, gone
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("a VM gone should not fail, got %v", err)
	}
	applier.runStrategyErr, applier.stopNowErr = nil, errors.New("boom")
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err == nil {
		t.Fatal("expected KubeVirt's error")
	}
}

// A VM whose own object went but one of whose disks did not is being deleted, which the API tells from a VM the
// cluster kept.
func TestDeleteVirtualMachineTellsDisksLeftFromAVMKept(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-web", ProjectID: "platform"}
	for kind, wantDisksLeft := range map[string]bool{"DataVolume": true, "PersistentVolumeClaim": true, "VirtualMachine": false} {
		applier := &recordingApplier{deleteErrs: map[string]error{kind: errors.New("no")}}
		err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteVirtualMachine(context.Background(), vm)
		if err == nil || errors.Is(err, domain.ErrVMDisksLeft) != wantDisksLeft {
			t.Errorf("%s fails: %v, disks left %v", kind, err, errors.Is(err, domain.ErrVMDisksLeft))
		}
	}
}

// forbidden refuses what the API's rules, as apiNeeds gives them, do not let it do, as the cluster would: a call the
// code makes is then in apiNeeds, which TestAPIMayDoWhatItDoes holds to the manifests. Kinds this package does not
// map are let through.
func forbidden(verb string, resource map[string]any) error {
	gvr, _, err := resourceMapping(resource)
	if err != nil {
		return nil
	}
	key := gvr.Group + "/" + gvr.Resource + ": "
	for _, needs := range apiNeeds {
		for _, need := range needs {
			if verbs, ok := strings.CutPrefix(need, key); ok && slices.Contains(strings.Fields(verbs), verb) {
				return nil
			}
		}
	}
	return apierrors.NewForbidden(gvr.GroupResource(), "", fmt.Errorf("%s is not in apiNeeds", verb))
}
