package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type Applier interface {
	// Apply creates resource or updates the one with its name. It sets the object's UID in resource.
	Apply(ctx context.Context, resource map[string]any) error
	// ApplyIfDifferent is Apply that only reads when the cluster has the object as this wrote it, whatever the
	// cluster has added. It does not set the UID.
	ApplyIfDifferent(ctx context.Context, resource map[string]any) error
	Delete(ctx context.Context, resource map[string]any) error
	// Ensure creates resource unless one with its name exists, which it leaves as it is. One that is being
	// deleted is an error.
	Ensure(ctx context.Context, resource map[string]any) error
	// DeleteAndWait deletes resource and returns once it is gone, or fails when ctx ends first. With settle it
	// first gives the controller that long to put its finalizer on the object: one deleted earlier goes at
	// once, whatever the controller is still doing with it. A Deployment is gone only after its pods.
	DeleteAndWait(ctx context.Context, resource map[string]any, settle time.Duration) error
	// Patch merge-patches resource onto the existing object with the same name.
	Patch(ctx context.Context, resource map[string]any) error
	// PatchIfDifferent is Patch that only reads when the object has what is in resource.
	PatchIfDifferent(ctx context.Context, resource map[string]any) error
	// PatchVPCRoutes merge-patches a Vpc's policy routes, keeping the ones there whose priority this version
	// does not use: a newer one that was rolled back may have put them there.
	PatchVPCRoutes(ctx context.Context, patch map[string]any) error
	// ReserveSubnetIPs adds addresses to those kube-ovn does not hand out in a Subnet, keeping the ones there.
	ReserveSubnetIPs(ctx context.Context, name string, ips []string) error
	// ReleaseSubnetIP takes one of them away.
	ReleaseSubnetIP(ctx context.Context, name string, ip string) error
	// SubnetIPState says whether kube-ovn may still hand out an address of a Subnet, and whether it has.
	SubnetIPState(ctx context.Context, name string, ip string) (available, used bool, err error)
	// SetSubnetACLs writes a Subnet's ACLs unless it has them already, and returns what kube-ovn has against the
	// Subnet as it is, "" for nothing. A Subnet that is not there is left out.
	SetSubnetACLs(ctx context.Context, name string, acls []any) (problem string, err error)
	// WaitSubnetUnused returns once no pod or VM has an address in a Subnet any more, or fails when ctx ends first.
	WaitSubnetUnused(ctx context.Context, name string) error
	// PatchPods merge-patches every unfinished pod that matches selector; matching none is not an error.
	PatchPods(ctx context.Context, namespace string, selector string, patch map[string]any) error
	// ListSecurityGroups names the kube-ovn SecurityGroups Fjord Cloud manages, load balancers' included.
	ListSecurityGroups(ctx context.Context) ([]string, error)
	// SecurityGroups returns those groups and the network guard's by name.
	SecurityGroups(ctx context.Context) (map[string]SecurityGroupState, error)
	// SecurityGroup returns one group's spec and status, or no spec when it is not there.
	SecurityGroup(ctx context.Context, name string) (spec, status map[string]any, err error)
	// PodAnnotations returns the annotations of the unfinished pods that have a label, by its value.
	PodAnnotations(ctx context.Context, namespace, label string) (map[string][]map[string]string, error)
	// VMAnnotations returns, by the ID of the VM or Kubernetes worker, the annotations of everything that carries its
	// network settings: its definition first, then its instance and its unfinished pods when it has them.
	VMAnnotations(ctx context.Context, namespace string) (map[string][]map[string]string, error)
	// ListFloatingIPs names the floating IP attachments that have an EIP or a rule in the cluster.
	ListFloatingIPs(ctx context.Context) ([]string, error)
	// UsableFloatingIPs names those whose gateway may take their target's traffic: their rule is in place, or it takes
	// it already.
	UsableFloatingIPs(ctx context.Context) (map[string]bool, error)
	SetVirtualMachineRunStrategy(ctx context.Context, namespace string, name string, runStrategy string) error
	// HaltVirtualMachine sets the run strategy Halted, so that the VM stays off also when it is being restarted.
	HaltVirtualMachine(ctx context.Context, namespace string, name string) error
	// RestartVirtualMachine reboots a running VM through KubeVirt's restart subresource.
	RestartVirtualMachine(ctx context.Context, namespace string, name string) error
	// StopVirtualMachineNow ends a VM's instance without waiting for its guest to shut down, through KubeVirt's
	// stop subresource. It returns ErrVirtualMachineNotRunning when there is no instance to end.
	StopVirtualMachineNow(ctx context.Context, namespace string, name string) error
	// MutateVirtualMachine reads a VirtualMachine, lets mutate edit it, and writes it back when mutate reports
	// a change, retrying from a fresh read when another writer got there first. It returns
	// ErrVirtualMachineNotFound when the VM does not exist.
	MutateVirtualMachine(ctx context.Context, namespace string, name string, mutate func(vm map[string]any) bool) error
	// Create makes resource. When one of its name is there it fails with ErrMadeElsewhere.
	Create(ctx context.Context, resource map[string]any) error
	// List returns the objects of a kind in namespace whose labels match selector.
	List(ctx context.Context, apiVersion string, kind string, namespace string, selector string) ([]map[string]any, error)
}

type Provisioner struct {
	namespace        string
	storageClassName string
	applier          Applier
	subnetDNSServers []string
	vpcDNSAddress    string
	diskAccessMode   string
	snapshotClass    string
	networkGuard     bool
	// toldLarger holds the claims, with what they asked for, logged as larger than the database says.
	toldLarger sync.Map
	// growTurn moves the claim a round of growClaims begins with on by one each round, so that claims the cluster does
	// not answer for do not keep the same place in front.
	growTurn atomic.Uint64
	// conflicts counts, for volumes and root disks apart and by claim name and uid, the rounds in a row whose grow of
	// the claim the cluster refused because the claim had changed since it was read.
	conflicts   map[growSide]map[string]int
	conflictsMu sync.Mutex
}

// UseNetworkGuard has new VMs on a subnet start with the network guard's groups.
func (p *Provisioner) UseNetworkGuard() { p.networkGuard = true }

// SetDiskAccessMode sets the access mode of VM root disks. ReadWriteMany lets KubeVirt live-migrate a VM
// when its storage class supports it; empty keeps ReadWriteOnce.
func (p *Provisioner) SetDiskAccessMode(mode string) {
	p.diskAccessMode = mode
}

// SetSubnetDNSServers sets the DNS servers handed to VMs attached to a VPC subnet. A VPC is isolated from the
// cluster DNS service, so without them such VMs get an unreachable resolver. Empty keeps the cluster DNS.
func (p *Provisioner) SetSubnetDNSServers(servers []string) {
	p.subnetDNSServers = servers
}

func NewProvisioner(namespace string, storageClassName string, applier Applier) *Provisioner {
	return &Provisioner{
		namespace:        namespace,
		storageClassName: storageClassName,
		applier:          applier,
	}
}

func (p *Provisioner) CreateVirtualMachine(ctx context.Context, plan domain.VirtualMachineProvisioningPlan) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	plan.NetworkGuard = p.networkGuard
	resources := BuildResources(p.namespace, p.storageClassName, plan)
	addMediaDrive(resources.VirtualMachine)
	return p.create(ctx, resources, plan.Subnet != nil, plan.VPCDNS)
}

// create makes the objects of a VM; inSubnet and vpcDNS say where it is and what it asks for names.
func (p *Provisioner) create(ctx context.Context, resources Resources, inSubnet, vpcDNS bool) error {
	if inSubnet {
		p.applySubnetDNS(resources.VirtualMachine, vpcDNS)
	}
	for _, dv := range append([]map[string]any{resources.DataVolume}, resources.CDROMs...) {
		if p.diskAccessMode != "" {
			dv["spec"].(map[string]any)["pvc"].(map[string]any)["accessModes"] = []any{p.diskAccessMode}
		}
		if err := p.applier.Apply(ctx, dv); err != nil {
			return err
		}
	}
	if err := p.applier.Apply(ctx, resources.VirtualMachine); err != nil || resources.FirstBoot == nil {
		return err
	}
	// Made after the VM, whose pod waits for it, so the cluster deletes it with the VM and the API needs no right
	// to read or delete Secrets.
	vm := resources.VirtualMachine["metadata"].(map[string]any)
	resources.FirstBoot["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{
		"apiVersion": resources.VirtualMachine["apiVersion"],
		"kind":       resources.VirtualMachine["kind"],
		"name":       vm["name"],
		"uid":        vm["uid"],
	}}
	return p.applier.Apply(ctx, resources.FirstBoot)
}

func (p *Provisioner) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	resources := BuildDeleteResources(p.namespace, vm)
	if err := p.applier.Delete(ctx, resources.VirtualMachine); err != nil {
		return err
	}
	var errs []error
	for _, name := range vmDiskNames(vm) {
		errs = append(errs, p.deleteDisk(ctx, name))
	}
	// The drive's copies go only when they say they are this VM's: another disk of their name is left, and logged.
	errs = append(errs, p.deleteMediaCopies(ctx, vm, vmMediaGenerations(vm)))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrVMDisksLeft, err)
	}
	return nil
}

// vmDiskNames are the disks that go with a VM. Every root disk it has had, so none outlives it: older ones whose
// removal failed, and any a revert made. And the CD-ROMs still recorded: an eject records itself only after its disk
// is deleted.
func vmDiskNames(vm domain.VirtualMachine) []string {
	var names []string
	for generation := 0; generation <= max(vm.RootDiskGeneration, vm.RevertDisk); generation++ {
		names = append(names, RootDiskName(vm.ID, generation))
	}
	if vm.InstallISOAttached {
		names = append(names, CDROMName(vm.ID, 0))
	}
	if vm.DriverISOImageID != "" {
		names = append(names, CDROMName(vm.ID, 1))
	}
	return names
}

// vmMediaGenerations number every copy the VM's own drive has had: an old one goes only once the VM has let it go,
// which may not have come. A disk that was in the way of a copy is not the VM's.
func vmMediaGenerations(vm domain.VirtualMachine) []int {
	var generations []int
	for generation := 1; generation <= vm.MediaNewest; generation++ {
		if !slices.Contains(vm.MediaLeft, generation) {
			generations = append(generations, generation)
		}
	}
	return generations
}

// EjectCDROM takes a CD-ROM out of a stopped VM and deletes the copy of the ISO in it. Doing it again changes
// nothing.
func (p *Provisioner) EjectCDROM(ctx context.Context, vm domain.VirtualMachine, index int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		spec := templateSpec(obj)
		devices := spec["domain"].(map[string]any)["devices"].(map[string]any)
		disks, diskGone := withoutNamed(devices["disks"].([]any), cdromDiskName(index))
		volumes, volumeGone := withoutNamed(spec["volumes"].([]any), cdromDiskName(index))
		devices["disks"], spec["volumes"] = disks, volumes
		return diskGone || volumeGone
	})
	if err != nil && !errors.Is(err, ErrVirtualMachineNotFound) {
		return err
	}
	return p.deleteDisk(ctx, CDROMName(vm.ID, index))
}

func (p *Provisioner) StartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	// A move may have ended without clearing up after itself, as when the API was set back to one that knows no moves.
	var untied error
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(resource map[string]any) bool {
		_, tied, _ := unstructured.NestedString(resource, "metadata", "annotations", tieAnnotation)
		_, halted, _ := unstructured.NestedString(resource, "metadata", "annotations", haltedAnnotation)
		if tied {
			untied = untieVM(resource)
		}
		unstructured.RemoveNestedField(resource, "metadata", "annotations", haltedAnnotation)
		return (tied || halted) && untied == nil
	})
	if err = errors.Join(err, untied); err != nil && !errors.Is(err, ErrVirtualMachineNotFound) {
		return err
	}
	return p.applier.SetVirtualMachineRunStrategy(ctx, p.namespace, vm.ID, "Always")
}

func (p *Provisioner) RestartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.RestartVirtualMachine(ctx, p.namespace, vm.ID)
}

// ForceStopVirtualMachine stops a VM without waiting for its guest, as pulling the power: a guest that does not
// answer the ACPI power button would otherwise keep it Stopping for its whole grace period, an hour for Windows.
func (p *Provisioner) ForceStopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	// A VM being deleted may be gone by now, which is what is wanted.
	if err := p.applier.HaltVirtualMachine(ctx, p.namespace, vm.ID); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	err := p.applier.StopVirtualMachineNow(ctx, p.namespace, vm.ID)
	if err != nil && !errors.Is(err, ErrVirtualMachineNotRunning) && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (p *Provisioner) StopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.HaltVirtualMachine(ctx, p.namespace, vm.ID)
}
