package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

type Store interface {
	Ping(ctx context.Context) error
	ListProjects(ctx context.Context) ([]domain.Project, error)
	NameHostVMs(ctx context.Context, ids []string) (map[string]domain.HostVM, error)
	ListMachineTypes(ctx context.Context) ([]domain.MachineType, error)
	ListAllMachineTypes(ctx context.Context) ([]domain.MachineType, error)
	CreateMachineType(ctx context.Context, input domain.MachineTypeInput) (domain.MachineType, error)
	UpdateMachineType(ctx context.Context, id string, update domain.MachineTypeUpdate) (domain.MachineType, error)
	DeleteMachineType(ctx context.Context, id string) error
	GetCustomMachineTypeSettings(ctx context.Context) (domain.CustomMachineTypeSettings, error)
	UpdateCustomMachineTypeSettings(ctx context.Context, settings domain.CustomMachineTypeSettings) (domain.CustomMachineTypeSettings, error)
	ListImages(ctx context.Context, projectID string) ([]domain.Image, error)
	CreateImage(ctx context.Context, projectID string, input domain.CreateImageInput) (domain.Image, error)
	DeleteImage(ctx context.Context, projectID string, imageID string, createdAt time.Time, deleteCache func()) error
	ListPublicImages(ctx context.Context) ([]domain.Image, error)
	CreatePublicImage(ctx context.Context, input domain.CreateImageInput) (domain.Image, error)
	DeletePublicImage(ctx context.Context, imageID string, createdAt time.Time, deleteCache func()) error
	ListVirtualMachines(ctx context.Context, projectID string) ([]domain.VirtualMachine, error)
	CreateVirtualMachine(ctx context.Context, projectID string, input domain.CreateVirtualMachineInput) (domain.VirtualMachineProvisioningPlan, error)
	GetVirtualMachine(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error)
	DeleteVirtualMachine(ctx context.Context, projectID string, vmID string) error
	// MarkVirtualMachineDeleting records that a VM's deletion was asked for, and which of its volumes the delete takes
	// with it, in place of those any delete before marked; ErrNotFound if it has no row.
	MarkVirtualMachineDeleting(ctx context.Context, projectID string, vmID string, volumeIDs []string) error
	ListDeletingVirtualMachines(ctx context.Context) ([]domain.VirtualMachine, error)
	// EjectCDROM records that a VM's CD-ROM (0 install ISO, 1 driver ISO) is empty; ErrNotFound if it was.
	EjectCDROM(ctx context.Context, projectID, vmID string, index int) error
	// InsertMedia records an ISO in a VM's own drive with a new copy number, before the copy is made; UndoMediaInsert
	// puts back what the drive held when the copy could not be made, and EjectMedia records the drive empty.
	InsertMedia(ctx context.Context, projectID, vmID, imageID string) (storepkg.MediaInsert, error)
	UndoMediaInsert(ctx context.Context, projectID, vmID string, in storepkg.MediaInsert, inTheWay bool) error
	MarkMediaCleared(ctx context.Context, read domain.VirtualMachine) error
	EjectMedia(ctx context.Context, projectID, vmID string) error
	ListNetworks(ctx context.Context, projectID string) ([]domain.Network, error)
	GetNetwork(ctx context.Context, projectID string, networkID string) (domain.Network, error)
	CreateNetwork(ctx context.Context, projectID string, name string, cidr string) (domain.Network, error)
	DeleteNetwork(ctx context.Context, projectID string, networkID string, clusterDelete func() error) (domain.Network, error)
	ListSubnets(ctx context.Context, projectID string, networkID string) ([]domain.Subnet, error)
	ListVPCsWithSubnets(ctx context.Context) (map[string]string, error)
	GetSubnet(ctx context.Context, projectID string, subnetID string) (domain.Subnet, error)
	CreateSubnet(ctx context.Context, projectID string, networkID string, name string, cidr string, subnetType string, gateway string) (domain.Subnet, error)
	DeleteSubnet(ctx context.Context, projectID string, subnetID string, clusterDelete func() error) (domain.Subnet, error)
	CheckProjectQuota(ctx context.Context, projectID string, more domain.ProjectAmounts) error
	CheckVirtualMachineQuota(ctx context.Context, projectID string, input domain.CreateVirtualMachineInput, volumes []domain.CreateVolumeInput) error
	projectUsageStore
	CreateVolume(ctx context.Context, projectID string, in domain.CreateVolumeInput) (domain.Volume, error)
	ListVolumes(ctx context.Context, projectID string) ([]domain.Volume, error)
	GetVolume(ctx context.Context, projectID string, id string) (domain.Volume, error)
	DeleteVolume(ctx context.Context, projectID string, id string, clusterDelete func(domain.Volume) error) error
	// ListVolumesGoingWithVM lists the volumes a VM's delete under way takes with it, DeleteVolumeWithVM deletes one
	// though it is still attached to the VM, and KeepVolumeFromVMDelete has the delete leave one.
	ListVolumesGoingWithVM(ctx context.Context, projectID, vmID string) ([]domain.Volume, error)
	DeleteVolumeWithVM(ctx context.Context, projectID, id, vmID string, clusterDelete func(domain.Volume) error) error
	KeepVolumeFromVMDelete(ctx context.Context, projectID, id string) error
	GrowVolume(ctx context.Context, projectID string, id string, sizeBytes int64) (domain.Volume, error)
	ListAllVolumes(ctx context.Context) ([]domain.Volume, error)
	GrowRootDisk(ctx context.Context, projectID string, vmID string, sizeBytes int64) (domain.VirtualMachine, error)
	ListAllVirtualMachines(ctx context.Context) ([]domain.VirtualMachine, error)
	AttachVolume(ctx context.Context, projectID string, volumeID string, vmID string) error
	DetachVolume(ctx context.Context, projectID string, volumeID string) error
	ListVolumesOfVM(ctx context.Context, projectID string, vmID string) ([]domain.Volume, error)
	CreateVolumeFromSnapshot(ctx context.Context, projectID string, name string, s domain.Snapshot) (domain.Volume, error)
	ListVolumesFromSnapshot(ctx context.Context, projectID string, snapshotID string) ([]domain.Volume, error)
	StartRevert(ctx context.Context, projectID string, volumeID string, snapshotID string, clusterCreate func(domain.Volume) error) (domain.Volume, error)
	FinishRevert(ctx context.Context, projectID string, volumeID string, disk int) (domain.Volume, error)
	EndRevert(ctx context.Context, projectID string, volumeID string, disk int, message string) error
	ListVolumesRevertingTo(ctx context.Context, projectID string, snapshotID string) ([]domain.Volume, error)
	CreateRootDiskSnapshot(ctx context.Context, projectID string, name string, vm domain.VirtualMachine) (domain.Snapshot, error)
	ListSnapshotsOfVM(ctx context.Context, projectID string, vmID string) ([]domain.Snapshot, error)
	ListUnreadySnapshotsOfVM(ctx context.Context, projectID string, vmID string) ([]domain.Snapshot, error)
	StartVMRevert(ctx context.Context, projectID string, vmID string, snapshotID string, clusterCreate func(domain.VirtualMachine) error) (domain.VirtualMachine, error)
	FinishVMRevert(ctx context.Context, projectID string, vmID string, disk int) (domain.VirtualMachine, error)
	EndVMRevert(ctx context.Context, projectID string, vmID string, disk int, message string) error
	ListVMsRevertingTo(ctx context.Context, projectID string, snapshotID string) ([]domain.VirtualMachine, error)
	CreateSnapshotImage(ctx context.Context, projectID string, input domain.CreateSnapshotImageInput) (domain.Image, error)
	ListImagesFillingFrom(ctx context.Context, projectID, snapshotID string) ([]domain.Image, error)
	CreateUploadImage(ctx context.Context, projectID *string, input domain.CreateUploadImageInput) (domain.Image, error)
	FinishImageUpload(ctx context.Context, imageID string, createdAt time.Time) (bool, error)
	FailImageUpload(ctx context.Context, imageID string, createdAt time.Time, message string) (bool, error)
	SetImageProgress(ctx context.Context, imageID string, createdAt time.Time, progress *int) error
	ImageFirmwareOfVM(ctx context.Context, projectID, vmID string) (osType string, firmware string, err error)
	CreateSnapshot(ctx context.Context, projectID string, name string, v domain.Volume) (domain.Snapshot, error)
	ListSnapshots(ctx context.Context, projectID string) ([]domain.Snapshot, error)
	ListSnapshotsOfVolume(ctx context.Context, projectID string, volumeID string) ([]domain.Snapshot, error)
	ListUnreadySnapshotsOfVolumes(ctx context.Context, projectID string, volumeIDs []string) ([]domain.Snapshot, error)
	GetSnapshot(ctx context.Context, projectID string, id string) (domain.Snapshot, error)
	MarkSnapshotReady(ctx context.Context, id string) error
	DeleteSnapshot(ctx context.Context, projectID string, id string, clusterDelete func(domain.Snapshot) error) error
	ListSecurityGroups(ctx context.Context, projectID, networkID string) ([]domain.SecurityGroup, error)
	GetSecurityGroup(ctx context.Context, projectID, groupID string) (domain.SecurityGroupDetail, error)
	CreateSecurityGroup(ctx context.Context, projectID, networkID, name, description string) (domain.SecurityGroupDetail, error)
	DeleteSecurityGroup(ctx context.Context, projectID, groupID string) error
	AddSecurityGroupRules(ctx context.Context, projectID, groupID string, inputs []domain.SecurityGroupRuleInput) ([]domain.SecurityGroupRule, error)
	DeleteSecurityGroupRules(ctx context.Context, projectID, groupID string, ruleIDs []string) ([]domain.SecurityGroupRule, error)
	RestoreSecurityGroupRules(ctx context.Context, groupID string, rules []domain.SecurityGroupRule) error
	ListSecurityGroupVMs(ctx context.Context, projectID, groupID string) ([]domain.SecurityGroupVM, error)
	ListVirtualMachineSecurityGroups(ctx context.Context, projectID, vmID string) ([]domain.SecurityGroupRef, error)
	SetVirtualMachineSecurityGroups(ctx context.Context, projectID, vmID string, groupIDs []string) ([]domain.SecurityGroupRef, error)
	ListAllSecurityGroups(ctx context.Context) ([]domain.SecurityGroupDetail, error)
	ListAllVMSecurityGroups(ctx context.Context) ([]domain.VMSecurityGroups, error)
	ListFloatingIPs(ctx context.Context, projectID string) ([]domain.FloatingIP, error)
	GetFloatingIP(ctx context.Context, projectID, id string) (domain.FloatingIP, error)
	GetFloatingIPOfTarget(ctx context.Context, projectID, targetType, targetID string) (domain.FloatingIP, error)
	AllocateFloatingIP(ctx context.Context, projectID string, ranges []domain.IPRange) (domain.FloatingIP, error)
	ReleaseFloatingIP(ctx context.Context, projectID, id string) error
	AttachFloatingIP(ctx context.Context, projectID, id string, target domain.FloatingIPTarget) (domain.FloatingIP, error)
	DetachFloatingIP(ctx context.Context, projectID, id string) error
	ListLoadBalancers(ctx context.Context, projectID, networkID string) ([]domain.LoadBalancer, error)
	GetLoadBalancer(ctx context.Context, projectID, id string) (domain.LoadBalancer, error)
	CreateContainer(ctx context.Context, projectID, privateIP string, input domain.ContainerInput) (domain.Container, error)
	ListContainers(ctx context.Context, projectID, networkID string) ([]domain.Container, error)
	ListAllContainers(ctx context.Context) ([]domain.Container, error)
	GetContainer(ctx context.Context, projectID, id string) (domain.Container, error)
	// StartContainer, RestartContainer and SetContainerImage make a container start afresh, unless it is stopped.
	StartContainer(ctx context.Context, projectID, id string) (domain.Container, error)
	RestartContainer(ctx context.Context, projectID, id string) (domain.Container, error)
	StopContainer(ctx context.Context, projectID, id string) (domain.Container, error)
	SetContainerImage(ctx context.Context, projectID, id, image string) (domain.Container, error)
	SetContainerSecurityGroups(ctx context.Context, projectID, id string, groupIDs []string) (domain.Container, error)
	MarkContainerLaunched(ctx context.Context, id string, generation int) error
	MarkContainerEnded(ctx context.Context, id string, generation, code int) error
	// MarkContainerDeleting comes before DeleteContainer, which only removes the record.
	MarkContainerDeleting(ctx context.Context, projectID, id string) error
	DeleteContainer(ctx context.Context, projectID, id string) error
	ListSecurityGroupContainers(ctx context.Context, projectID, groupID string) ([]domain.SecurityGroupVM, error)
	ListLoadBalancersOfContainer(ctx context.Context, projectID, containerID string) ([]domain.LoadBalancer, error)
	RemoveLoadBalancerContainer(ctx context.Context, projectID, containerID string) error
	ListLoadBalancersOfVM(ctx context.Context, projectID, vmID string) ([]domain.LoadBalancer, error)
	ListAllLoadBalancers(ctx context.Context) ([]domain.LoadBalancer, error)
	ListSubnetReservedIPs(ctx context.Context, subnetID string) ([]string, error)
	CreateLoadBalancer(ctx context.Context, projectID, subnetID, name, privateIP string, listeners []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error)
	ReplaceLoadBalancerListeners(ctx context.Context, projectID, id string, listeners []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error)
	// MarkLoadBalancerDeleting comes before DeleteLoadBalancer, which only removes the record.
	MarkLoadBalancerDeleting(ctx context.Context, projectID, id string) error
	DeleteLoadBalancer(ctx context.Context, projectID, id string) error
	// RemoveLoadBalancerTarget takes a VM out of every load balancer.
	RemoveLoadBalancerTarget(ctx context.Context, projectID, vmID string) error
	// GetChosenPrivateIP returns the private IP the user chose for a VM, empty when they left it to the network.
	GetChosenPrivateIP(ctx context.Context, vmID string) (string, error)
	ListVPCDNS(ctx context.Context) ([]domain.VPCDNS, error)
	// GetVPCDNS returns a VPC's DNS server, or ErrNotFound when it has none.
	GetVPCDNS(ctx context.Context, networkID string) (domain.VPCDNS, error)
	// ListNetworksWithoutDNS lists the VPCs that have a subnet but no DNS server.
	ListNetworksWithoutDNS(ctx context.Context) ([]domain.Network, error)
	SaveVPCDNS(ctx context.Context, networkID, subnetID, privateIP string) error
	DeleteVPCDNS(ctx context.Context, networkID string) error
	// ListTargetSecurityGroups returns the security groups of VMs and containers by ID, as far as domain.InboundAllowed needs them.
	ListTargetSecurityGroups(ctx context.Context, projectID string, targetIDs []string) (map[string][]domain.SecurityGroupDetail, error)
}

// ImageProber reads an image's virtual disk size from its URL.
type ImageProber interface {
	VirtualSize(ctx context.Context, url string) (int64, error)
}

// RegistryChecker refuses the registries container images may not come from, with imageprobe.ErrBlocked.
type RegistryChecker interface {
	CheckRegistry(ctx context.Context, registry string) error
}

type Provisioner interface {
	CreateVirtualMachine(ctx context.Context, plan domain.VirtualMachineProvisioningPlan) error
	DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error
	StartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error
	StopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error
	ForceStopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error
	RestartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error
	// SetVirtualMachineDNS makes a VM ask its VPC's DNS server from its next start on, or no longer.
	SetVirtualMachineDNS(ctx context.Context, vm domain.VirtualMachine, vpcDNS bool) error
	CreateVolume(ctx context.Context, v domain.Volume) error
	DeleteVolume(ctx context.Context, v domain.Volume) error
	// GrowVolumeDisks asks the cluster for the size of each volume whose disk asks for less; never for less.
	// current reads a volume again just before its claim is asked.
	GrowVolumeDisks(ctx context.Context, volumes []domain.Volume, current func(context.Context, domain.Volume) (domain.Volume, error)) error
	// GrowRootDisks does the same for each VM's current root disk.
	GrowRootDisks(ctx context.Context, vms []domain.VirtualMachine, current func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error
	// VolumeDisksUnknown and RootDisksUnknown name and log the disks a delete leaves for not being known to the
	// database, as after a restored backup. They never fail.
	VolumeDisksUnknown(ctx context.Context, v domain.Volume) []string
	RootDisksUnknown(ctx context.Context, vm domain.VirtualMachine) []string
	AttachVolume(ctx context.Context, vmID string, v domain.Volume) error
	DetachVolume(ctx context.Context, vmID string, volumeID string) error
	CreateSnapshot(ctx context.Context, s domain.Snapshot) error
	DeleteSnapshot(ctx context.Context, s domain.Snapshot) error
	CreateRevertDisk(ctx context.Context, v domain.Volume) error
	DeleteRevertDisk(ctx context.Context, v domain.Volume) error
	DeleteVolumeDisk(ctx context.Context, v domain.Volume, generation int) error
	CreateRootRevertDisk(ctx context.Context, vm domain.VirtualMachine) error
	DeleteRootDisk(ctx context.Context, vm domain.VirtualMachine, generation int) error
	UseRootDisk(ctx context.Context, vm domain.VirtualMachine, generation int) error
	// EjectCDROM takes a CD-ROM out of a stopped VM and deletes the copy of the ISO in it.
	EjectCDROM(ctx context.Context, vm domain.VirtualMachine, index int) error
	// MediaDrive says whether the VM has its own drive; InsertMedia copies an ISO into it as the copy of this
	// generation, adding the drive when it is missing; EjectMedia empties it; DeleteMedia deletes an old copy.
	MediaDrive(ctx context.Context, vm domain.VirtualMachine) (drive bool, holds int, err error)
	InsertMedia(ctx context.Context, vm domain.VirtualMachine, iso domain.Image, generation int) error
	EjectMedia(ctx context.Context, vm domain.VirtualMachine) error
	DeleteMedia(ctx context.Context, vm domain.VirtualMachine, generations []int) error
}

// ImageCache keeps registered images imported in the cluster so VMs clone them instead of downloading.
type ImageCache interface {
	// Delete removes the cache of an image that failed or is being deleted.
	Delete(ctx context.Context, imageID string) error
}

// BootLogReader reads a VM's serial console output since it last started.
type BootLogReader interface {
	BootLog(ctx context.Context, vmID string) (string, error)
}

type StatusReader interface {
	GetVirtualMachineStatus(ctx context.Context, vm domain.VirtualMachine) (string, error)
	// VirtualMachineConsoleOpen says whether a VM's console can be opened now.
	VirtualMachineConsoleOpen(ctx context.Context, vm domain.VirtualMachine) (bool, error)
	// VirtualMachineStatuses reads those of a project's VMs at once, for showing: they can be a second old. One it
	// could not read is left out.
	VirtualMachineStatuses(ctx context.Context, projectID string, vms []domain.VirtualMachine) (map[string]string, error)
	GetVirtualMachineDetail(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachineDetail, error)
	// FailedDisk is a disk that keeps the VM from starting, as it could not be made; nil when there is none.
	FailedDisk(ctx context.Context, vmID string) (*domain.FailedDisk, error)
	GetPreflight(ctx context.Context) (domain.PreflightResult, error)
	// VirtualMachineLeft tells what the cluster still holds of a deleted VM, as "kind name": nothing once it has let it go.
	VirtualMachineLeft(ctx context.Context, vm domain.VirtualMachine) ([]string, error)
}

// NetworkStatusReader reads how far the cluster has got with a VPC or subnet: Ready, Provisioning, Failed
// (with a message) or Missing.
type NetworkStatusReader interface {
	GetNetworkStatus(ctx context.Context, network domain.Network) (status string, message string, err error)
	GetSubnetStatus(ctx context.Context, subnet domain.Subnet) (status string, message string, err error)
	// HasExternalNetwork says whether the kube-ovn external network that public subnets' NAT gateway uses exists.
	HasExternalNetwork(ctx context.Context, name string) (bool, error)
	// VirtualMachineIPs returns the address the network gave each running VM of a project, or for "" of all projects,
	// in its VPC, by VM ID,
	// empty when it cannot be told. A VM that is off is left out.
	VirtualMachineIPs(ctx context.Context, projectID string) (map[string]string, error)
	// SecurityGroupsInUse says whether a VM instance of a project, one that is shutting down included, still has
	// any of the groups.
	SecurityGroupsInUse(ctx context.Context, projectID string, groups []domain.SecurityGroup) (bool, error)
	// ReadyFloatingIPs returns the cluster names of the floating IP attachments that work.
	ReadyFloatingIPs(ctx context.Context) (map[string]bool, error)
	// FloatingIPsToRoute returns those that will work once they are attached again, as their gateway is ready.
	FloatingIPsToRoute(ctx context.Context) (map[string]bool, error)
	// SubnetAddresses returns the addresses in use in a subnet, each with the name of the pod or VM that has it.
	SubnetAddresses(ctx context.Context, subnet domain.Subnet) (map[string]string, error)
	// LoadBalancerState says whether a load balancer runs, and gives each target's state by "<port>/<target ID>".
	LoadBalancerState(ctx context.Context, lb domain.LoadBalancer) (ready bool, targets map[string]string, err error)
}

type ConsoleStreamer interface {
	StreamVirtualMachineConsole(w http.ResponseWriter, r *http.Request, vm domain.VirtualMachine) error
	// ConsoleInUse reports whether a browser is connected to the VM's console; connecting again cuts it off.
	ConsoleInUse(vmID string) bool
	// StreamVirtualMachineScreen relays the VM's screen (VNC); ScreenInUse is ConsoleInUse for it.
	StreamVirtualMachineScreen(w http.ResponseWriter, r *http.Request, vm domain.VirtualMachine) error
	ScreenInUse(vmID string) bool
}

type noopProvisioner struct{}

func (noopProvisioner) CreateVirtualMachine(context.Context, domain.VirtualMachineProvisioningPlan) error {
	return nil
}

func (noopProvisioner) DeleteVirtualMachine(context.Context, domain.VirtualMachine) error {
	return nil
}

func (noopProvisioner) StartVirtualMachine(context.Context, domain.VirtualMachine) error {
	return nil
}

func (noopProvisioner) StopVirtualMachine(context.Context, domain.VirtualMachine) error {
	return nil
}

func (noopProvisioner) ForceStopVirtualMachine(context.Context, domain.VirtualMachine) error {
	return nil
}

func (noopProvisioner) RestartVirtualMachine(context.Context, domain.VirtualMachine) error {
	return nil
}

func (noopProvisioner) SetVirtualMachineDNS(context.Context, domain.VirtualMachine, bool) error {
	return nil
}

func (noopProvisioner) CreateVolume(context.Context, domain.Volume) error { return nil }
func (noopProvisioner) GrowVolumeDisks(context.Context, []domain.Volume, func(context.Context, domain.Volume) (domain.Volume, error)) error {
	return nil
}
func (noopProvisioner) GrowRootDisks(context.Context, []domain.VirtualMachine, func(context.Context, domain.VirtualMachine) (domain.VirtualMachine, error)) error {
	return nil
}
func (noopProvisioner) DeleteVolume(context.Context, domain.Volume) error                 { return nil }
func (noopProvisioner) VolumeDisksUnknown(context.Context, domain.Volume) []string        { return nil }
func (noopProvisioner) RootDisksUnknown(context.Context, domain.VirtualMachine) []string  { return nil }
func (noopProvisioner) AttachVolume(context.Context, string, domain.Volume) error         { return nil }
func (noopProvisioner) DetachVolume(context.Context, string, string) error                { return nil }
func (noopProvisioner) CreateSnapshot(context.Context, domain.Snapshot) error             { return nil }
func (noopProvisioner) DeleteSnapshot(context.Context, domain.Snapshot) error             { return nil }
func (noopProvisioner) CreateRevertDisk(context.Context, domain.Volume) error             { return nil }
func (noopProvisioner) DeleteRevertDisk(context.Context, domain.Volume) error             { return nil }
func (noopProvisioner) DeleteVolumeDisk(context.Context, domain.Volume, int) error        { return nil }
func (noopProvisioner) CreateRootRevertDisk(context.Context, domain.VirtualMachine) error { return nil }
func (noopProvisioner) DeleteRootDisk(context.Context, domain.VirtualMachine, int) error  { return nil }
func (noopProvisioner) UseRootDisk(context.Context, domain.VirtualMachine, int) error     { return nil }
func (noopProvisioner) EjectCDROM(context.Context, domain.VirtualMachine, int) error      { return nil }
func (noopProvisioner) MediaDrive(context.Context, domain.VirtualMachine) (bool, int, error) {
	return true, 0, nil
}
func (noopProvisioner) InsertMedia(context.Context, domain.VirtualMachine, domain.Image, int) error {
	return nil
}
func (noopProvisioner) EjectMedia(context.Context, domain.VirtualMachine) error         { return nil }
func (noopProvisioner) DeleteMedia(context.Context, domain.VirtualMachine, []int) error { return nil }

type noopStatusReader struct{}

func (noopStatusReader) GetVirtualMachineStatus(_ context.Context, vm domain.VirtualMachine) (string, error) {
	return vm.Status, nil
}

func (noopStatusReader) VirtualMachineConsoleOpen(_ context.Context, vm domain.VirtualMachine) (bool, error) {
	return vm.Status == "Running", nil
}

func (noopStatusReader) VirtualMachineStatuses(context.Context, string, []domain.VirtualMachine) (map[string]string, error) {
	return nil, nil
}

func (noopStatusReader) GetVirtualMachineDetail(_ context.Context, vm domain.VirtualMachine) (domain.VirtualMachineDetail, error) {
	return domain.VirtualMachineDetail{VirtualMachine: vm, RuntimeStatus: vm.Status}, nil
}

func (noopStatusReader) FailedDisk(context.Context, string) (*domain.FailedDisk, error) {
	return nil, nil
}

func (noopStatusReader) VirtualMachineLeft(context.Context, domain.VirtualMachine) ([]string, error) {
	return nil, nil
}

func (noopStatusReader) GetPreflight(context.Context) (domain.PreflightResult, error) {
	return domain.PreflightResult{
		Status: "Warning",
		Checks: []domain.PreflightCheck{{
			Name:    "kubevirt",
			Status:  "Unknown",
			Message: "KubeVirt integration is disabled",
		}},
	}, nil
}

type noopConsoleStreamer struct{}

func (noopConsoleStreamer) StreamVirtualMachineConsole(http.ResponseWriter, *http.Request, domain.VirtualMachine) error {
	return nil
}

func (noopConsoleStreamer) ConsoleInUse(string) bool {
	return false
}

func (noopConsoleStreamer) StreamVirtualMachineScreen(http.ResponseWriter, *http.Request, domain.VirtualMachine) error {
	return nil
}

func (noopConsoleStreamer) ScreenInUse(string) bool {
	return false
}

type NetworkProvisioner interface {
	CreateNetwork(ctx context.Context, network domain.Network) error
	DeleteNetwork(ctx context.Context, network domain.Network) error
	// publicSubnets are the VPC's public subnets including the new one; they drive the shared NAT gateway and egress routes.
	CreateSubnet(ctx context.Context, ovnVPCName string, subnet domain.Subnet, publicSubnets []domain.Subnet) error
	// remainingPublicSubnets are the VPC's public subnets left once this one is deleted.
	DeleteSubnet(ctx context.Context, ovnVPCName string, subnet domain.Subnet, remainingPublicSubnets []domain.Subnet) error
	// SyncNetworkGuards writes the groups that close the cluster's ranges to every VPC, where they differ.
	SyncNetworkGuards(ctx context.Context) error
	// SyncSubnetGuards writes what the subnets of a VPC may reach, as the database has the VPC's subnets now. The
	// caller holds the VPC lock.
	SyncSubnetGuards(ctx context.Context, ovnVPCName string) error
	// ApplySecurityGroup writes a group and its twin with all of their rules at once, replacing what is there.
	ApplySecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) error
	// ChangeSecurityGroup writes a group that VMs may have, its twin first, and returns when the network is done with
	// both. It returns domain.ErrSecurityGroupPending when the network takes longer than ctx, and
	// domain.ErrSecurityGroupHalfWritten when only the twin was written.
	ChangeSecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) error
	// SecurityGroupApplied says whether the network has a group and its twin as given.
	SecurityGroupApplied(ctx context.Context, group domain.SecurityGroupDetail) (bool, error)
	// ReplaceSecurityGroup writes only the group given, which may be a twin, and gives a way to ask whether the network
	// is done with it, nil for a group that was not there.
	ReplaceSecurityGroup(ctx context.Context, group domain.SecurityGroupDetail) (handled func(context.Context) (bool, error), err error)
	// GuardLoadBalancerPods closes the cluster's ranges to load balancers' pods that were started again.
	GuardLoadBalancerPods(ctx context.Context, lbs []domain.LoadBalancer) error
	DeleteSecurityGroup(ctx context.Context, group domain.SecurityGroup) error
	// SetVirtualMachineSecurityGroups replaces the groups of a VM, running or not, without restarting it.
	SetVirtualMachineSecurityGroups(ctx context.Context, vm domain.VirtualMachine, subnet domain.Subnet, groups []domain.SecurityGroupRef) error
	// SecurityGroupDrift says which of groups, and which VMs' groups, are not in the cluster as given.
	SecurityGroupDrift(ctx context.Context, groups []domain.SecurityGroupDetail, vms []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error)
	// publicSubnets are the VPC's public subnets. DetachFloatingIP returns once the address leads nowhere.
	AttachFloatingIP(ctx context.Context, ovnVPCName string, ip domain.FloatingIP, publicSubnets []domain.Subnet) error
	DetachFloatingIP(ctx context.Context, ovnVPCName string, ip domain.FloatingIP, publicSubnets []domain.Subnet) error
	// ApplyLoadBalancer writes a load balancer as it is; targets without a private IP get no traffic.
	ApplyLoadBalancer(ctx context.Context, lb domain.LoadBalancer, subnet domain.Subnet, ovnVPCName string) error
	// DeleteLoadBalancer returns once the load balancer is gone. It can be repeated after a failure.
	DeleteLoadBalancer(ctx context.Context, lb domain.LoadBalancer, subnet domain.Subnet, ovnVPCName string) error
	// ReserveSubnetIP keeps the network from handing out an address of a subnet; ReleaseSubnetIP gives it back.
	ReserveSubnetIP(ctx context.Context, ovnVPCName string, subnet domain.Subnet, ip string) error
	ReleaseSubnetIP(ctx context.Context, ovnVPCName string, subnet domain.Subnet, ip string) error
	// ReserveAddress keeps the network from giving an address a user chose for a VM to anything else. It returns
	// kubevirt.ErrAddressInUse when that has happened already; the caller releases the address after any error.
	ReserveAddress(ctx context.Context, subnet domain.Subnet, ip string) error
	ReleaseAddress(ctx context.Context, subnet domain.Subnet, ip string) error
	// ApplyVPCDNS writes a VPC's DNS server, which the store must have already, with these records.
	ApplyVPCDNS(ctx context.Context, d domain.VPCDNS, records []domain.DNSRecord) error
	// DeleteVPCDNS returns once the server is gone. ReleaseVPCDNS frees its address after the store forgot it.
	DeleteVPCDNS(ctx context.Context, d domain.VPCDNS) error
	ReleaseVPCDNS(ctx context.Context, d domain.VPCDNS) error
}

type noopNetworkProvisioner struct{}

func (noopNetworkProvisioner) ReserveSubnetIP(context.Context, string, domain.Subnet, string) error {
	return nil
}
func (noopNetworkProvisioner) ReleaseSubnetIP(context.Context, string, domain.Subnet, string) error {
	return nil
}

func (noopNetworkProvisioner) CreateNetwork(context.Context, domain.Network) error { return nil }
func (noopNetworkProvisioner) DeleteNetwork(context.Context, domain.Network) error { return nil }
func (noopNetworkProvisioner) ChangeSecurityGroup(context.Context, domain.SecurityGroupDetail) error {
	return nil
}
func (noopNetworkProvisioner) SecurityGroupApplied(context.Context, domain.SecurityGroupDetail) (bool, error) {
	return true, nil
}
func (noopNetworkProvisioner) ApplySecurityGroup(context.Context, domain.SecurityGroupDetail) error {
	return nil
}
func (noopNetworkProvisioner) DeleteSecurityGroup(context.Context, domain.SecurityGroup) error {
	return nil
}
func (noopNetworkProvisioner) ReplaceSecurityGroup(context.Context, domain.SecurityGroupDetail) (func(context.Context) (bool, error), error) {
	return nil, nil
}

func (noopNetworkProvisioner) GuardLoadBalancerPods(context.Context, []domain.LoadBalancer) error {
	return nil
}

func (noopNetworkProvisioner) SecurityGroupDrift(context.Context, []domain.SecurityGroupDetail, []domain.VMSecurityGroups) (domain.SecurityGroupDrift, error) {
	return domain.SecurityGroupDrift{}, nil
}

func (noopNetworkProvisioner) SetVirtualMachineSecurityGroups(context.Context, domain.VirtualMachine, domain.Subnet, []domain.SecurityGroupRef) error {
	return nil
}
func (noopNetworkProvisioner) AttachFloatingIP(context.Context, string, domain.FloatingIP, []domain.Subnet) error {
	return nil
}
func (noopNetworkProvisioner) DetachFloatingIP(context.Context, string, domain.FloatingIP, []domain.Subnet) error {
	return nil
}
func (noopNetworkProvisioner) ApplyLoadBalancer(context.Context, domain.LoadBalancer, domain.Subnet, string) error {
	return nil
}
func (noopNetworkProvisioner) DeleteLoadBalancer(context.Context, domain.LoadBalancer, domain.Subnet, string) error {
	return nil
}
func (noopNetworkProvisioner) ReserveAddress(context.Context, domain.Subnet, string) error {
	return nil
}
func (noopNetworkProvisioner) ReleaseAddress(context.Context, domain.Subnet, string) error {
	return nil
}
func (noopNetworkProvisioner) ApplyVPCDNS(context.Context, domain.VPCDNS, []domain.DNSRecord) error {
	return nil
}
func (noopNetworkProvisioner) DeleteVPCDNS(context.Context, domain.VPCDNS) error  { return nil }
func (noopNetworkProvisioner) ReleaseVPCDNS(context.Context, domain.VPCDNS) error { return nil }
func (noopNetworkProvisioner) CreateSubnet(context.Context, string, domain.Subnet, []domain.Subnet) error {
	return nil
}
func (noopNetworkProvisioner) SyncNetworkGuards(context.Context) error { return nil }

func (noopNetworkProvisioner) SyncSubnetGuards(context.Context, string) error { return nil }
func (noopNetworkProvisioner) DeleteSubnet(context.Context, string, domain.Subnet, []domain.Subnet) error {
	return nil
}

// overlappingReservedCIDR returns the first reserved range that cidr overlaps.
func overlappingReservedCIDR(cidr string, reserved []netip.Prefix) (string, bool) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return "", false
	}
	for _, r := range reserved {
		if r.Overlaps(prefix) {
			return r.String(), true
		}
	}
	return "", false
}

// VPCsInReservedRanges names the VPCs from before a range was reserved. The network guard opens a VPC's own range, so
// what is reserved is not closed to these.
func VPCsInReservedRanges(vpcs []domain.VPCRanges, reserved []netip.Prefix) []string {
	var out []string
	for _, vpc := range vpcs {
		for _, cidr := range vpc.CIDRs {
			if r, ok := overlappingReservedCIDR(cidr, reserved); ok {
				out = append(out, fmt.Sprintf("%s (%s overlaps %s)", vpc.ID, cidr, r))
			}
		}
	}
	return out
}

// rollbackSubnet removes a subnet whose provisioning failed. clusterDelete is as for the store. The caller
// holds the VPC lock from before the record was saved, so no later public subnet exists yet and the store
// does not refuse the delete for hosting the NAT gateway.
func rollbackSubnet(ctx context.Context, store Store, subnet domain.Subnet, clusterDelete func() error) {
	if _, err := store.DeleteSubnet(ctx, subnet.ProjectID, subnet.ID, clusterDelete); err != nil {
		log.Printf("roll back subnet %s: %v", subnet.ID, err)
	}
}

// publicSubnetsOf lists the public subnets in subnet's VPC, leaving out excludeID. Private subnets do not
// touch the NAT gateway, so they get nil without a lookup.
func publicSubnetsOf(ctx context.Context, store Store, subnet domain.Subnet, excludeID string) ([]domain.Subnet, error) {
	if subnet.Type != "public" {
		return nil, nil
	}
	subnets, err := store.ListSubnets(ctx, subnet.ProjectID, subnet.NetworkID)
	if err != nil {
		return nil, err
	}
	var public []domain.Subnet
	for _, s := range subnets {
		if s.Type == "public" && s.ID != excludeID {
			public = append(public, s)
		}
	}
	return public, nil
}

type Dependencies struct {
	Version            string
	Store              Store
	Provisioner        Provisioner
	StatusReader       StatusReader
	ConsoleStreamer    ConsoleStreamer
	NetworkProvisioner NetworkProvisioner
	// ReservedCIDRs are ranges a VPC CIDR must not overlap (cluster pod/service/kube-ovn ranges).
	ReservedCIDRs []netip.Prefix
	// ImageProber reads image sizes at registration; nil skips it.
	ImageProber ImageProber
	// Registries checks where container images come from; nil skips it.
	Registries RegistryChecker
	// NetworkStatusReader reports VPCs' and subnets' state in the cluster; nil keeps the stored status.
	NetworkStatusReader NetworkStatusReader
	// FloatingIPNetworks lists the attached floating IPs for the loop that finishes attaches; nil runs no loop.
	FloatingIPNetworks FloatingIPNetworks
	// OVNExternalNetwork names the kube-ovn external network public subnets egress through.
	OVNExternalNetwork string
	// FloatingIPRanges are the addresses floating IPs are allocated from; none turns them off.
	FloatingIPRanges []domain.IPRange
	// FloatingIPNetwork names the kube-ovn external network those addresses are on.
	FloatingIPNetwork string
	// VPCNetworkingUnavailable is set when VMs are provisioned but VPC networking (kube-ovn) is not: a VM
	// attached to a subnet would never start, so VM creation with a subnet is refused.
	VPCNetworkingUnavailable bool
	// VPCDNS gives every VPC a DNS server that knows its VMs by name.
	VPCDNS bool
	// BootLogReader serves the VM boot log; nil answers 501.
	BootLogReader BootLogReader
	// ImageCache imports newly registered images into the cluster; nil keeps images download-only.
	ImageCache ImageCache
	// ImageUploader sends uploaded image files into the cluster; nil refuses uploads.
	ImageUploader ImageUploader
	// ImageUploads tracks the uploads this process is streaming; required with ImageUploader.
	ImageUploads *UploadTable
	// ImageUploadMaxBytes is the largest file an upload may register.
	ImageUploadMaxBytes int64
	// VolumeStateReader works out volumes' status from the cluster; nil reports them from the store alone.
	VolumeStateReader VolumeStateReader
	// VolumeGrowth says whether volumes' disks can grow; nil says they cannot.
	VolumeGrowth VolumeGrowthReader
	// SnapshotStateReader reads snapshots from the cluster; nil turns snapshots off.
	SnapshotStateReader SnapshotStateReader
	// Containers runs containers; nil turns them off.
	Containers ContainerCluster
	// Kubernetes runs users' Kubernetes clusters; nil turns them off.
	Kubernetes *Kubernetes
	// VMMoves moves running VMs between hosts; nil turns that off.
	VMMoves *VMMoves
	// VMUsage has what VMs used, which VMUsageSync writes; nil turns monitoring off.
	VMUsage VMUsageStore
	// Hosts tells admins of the servers that VMs run on; nil without a cluster.
	Hosts HostReader
	// HostUsage has what the hosts used, which the sync of NewHostUsageSync writes; nil turns it off.
	HostUsage HostUsageStore
	// Storage has how full the storages were and what was given, and Storages says which there are; without both they
	// are not shown.
	Storage  StorageStore
	Storages StorageReader
}

func NewRouter(version string, store Store) http.Handler {
	return NewRouterWithProvisioner(version, store, noopProvisioner{})
}

func NewRouterWithProvisioner(version string, store Store, provisioner Provisioner) http.Handler {
	return NewRouterWithProvisionerAndStatusReader(version, store, provisioner, noopStatusReader{})
}

func NewRouterWithProvisionerAndStatusReader(version string, store Store, provisioner Provisioner, statusReader StatusReader) http.Handler {
	return NewRouterWithProvisionerStatusReaderAndConsoleStreamer(version, store, provisioner, statusReader, noopConsoleStreamer{})
}

func NewRouterWithProvisionerStatusReaderAndConsoleStreamer(version string, store Store, provisioner Provisioner, statusReader StatusReader, consoleStreamer ConsoleStreamer) http.Handler {
	return NewRouterWithDependencies(Dependencies{
		Version:         version,
		Store:           store,
		Provisioner:     provisioner,
		StatusReader:    statusReader,
		ConsoleStreamer: consoleStreamer,
	})
}

func NewRouterWithDependencies(deps Dependencies) http.Handler {
	router, _, _, _, _, _, _, _, _ := NewRouterWithSyncs(deps)
	return router
}

// NewRouterWithSyncs also returns the loops that keep load balancers, DNS servers, containers, Kubernetes clusters,
// what subnets reach, floating IPs and security groups up to date. They share the VPC locks of the router's handlers,
// so no two change a VPC at the same time.
func NewRouterWithSyncs(deps Dependencies) (http.Handler, *LoadBalancerSync, *VPCDNSSync, *ContainerSync, *KubernetesSync, *VMDeleteSync, *SubnetGuardSync, *FloatingIPSync, *SecurityGroupSync) {
	version := deps.Version
	store := deps.Store
	provisioner := deps.Provisioner
	statusReader := deps.StatusReader
	consoleStreamer := deps.ConsoleStreamer
	networkProvisioner := deps.NetworkProvisioner
	if provisioner == nil {
		provisioner = noopProvisioner{}
	}
	if statusReader == nil {
		statusReader = noopStatusReader{}
	}
	if consoleStreamer == nil {
		consoleStreamer = noopConsoleStreamer{}
	}
	if networkProvisioner == nil {
		networkProvisioner = noopNetworkProvisioner{}
	}
	locks := &vpcLocks{}
	vmLocks := &vpcLocks{}
	if deps.VMMoves != nil {
		deps.VMMoves.locks = vmLocks
		if deps.SnapshotStateReader != nil {
			deps.SnapshotStateReader = movesAware{deps.SnapshotStateReader, deps.VMMoves}
		}
	}
	floatingIPs := floatingIPRoutes{deps, store, networkProvisioner, locks}
	loadBalancers := loadBalancerRoutes{deps, store, networkProvisioner, locks, &sync.Map{}}
	dns := vpcDNS{deps, store, networkProvisioner, locks, &sync.Map{}}
	router := chi.NewRouter()
	router.Use(cors.Handler(devCORS))
	router.Use(finishChanges)

	router.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"service": "fjord-api",
			"status":  "ok",
		})
	})

	features := clusterFeatures{known: map[string]bool{}}
	router.Get("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		has, unread := features.read(r.Context(), map[string]func(context.Context) (bool, error){
			"publicSubnets": func(ctx context.Context) (bool, error) { return readPublicSubnets(ctx, deps) },
			"floatingIps":   func(ctx context.Context) (bool, error) { return readFloatingIPs(ctx, deps) },
			"snapshots":     func(ctx context.Context) (bool, error) { return readSnapshots(ctx, deps.SnapshotStateReader) },
			"containers":    func(ctx context.Context) (bool, error) { return readContainers(ctx, deps) },
			"kubernetes":    func(ctx context.Context) (bool, error) { return readKubernetes(ctx, deps) },
			"volumeGrowth":  func(ctx context.Context) (bool, error) { return readVolumeGrowth(ctx, deps.VolumeGrowth) },
		})
		status := "ok"
		if store != nil {
			if err := store.Ping(r.Context()); err != nil {
				status = "degraded"
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"service": "fjord-api",
			"status":  status,
			"version": version,
			// The console hides VPC and subnet creation when this is false.
			"vpcNetworking": !deps.VPCNetworkingUnavailable,
			// The console offers private subnets only when this is false.
			"publicSubnets": has["publicSubnets"],
			// The console hides floating IPs when this is false.
			"floatingIps": has["floatingIps"],
			// The console offers to grow disks only when this is true.
			"volumeGrowth": has["volumeGrowth"],
			// The console hides snapshots when this is false.
			"snapshots": has["snapshots"],
			// The console offers key pairs only when this is true: an older API has none.
			"keyPairs": true,
			// The console shows what VMs use only when this is true.
			"monitoring": deps.VMUsage != nil,
			// The console hides containers when this is false.
			"containers": has["containers"],
			// The console hides Kubernetes clusters when this is false, and offers these versions.
			"kubernetes":         has["kubernetes"],
			"kubernetesVersions": kubernetesVersions(deps),
			// The console offers admins to move VMs between hosts only when this is true.
			"vmMoves": deps.VMMoves != nil,
			// Those of the above that the cluster did not tell of and never did before. They are true, so that nothing is
			// hidden that may be there.
			"unread": unread,
		})
	})

	router.Get("/api/v1/projects", func(w http.ResponseWriter, r *http.Request) {
		projects, err := store.ListProjects(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "PROJECTS_UNAVAILABLE", "failed to list projects")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": projects})
	})

	// Projects choose from enabled machine types. includeDisabled=true also returns hidden ones, so the console can
	// still show the size of VMs created from a machine type that was later hidden.
	router.Get("/api/v1/machine-types", func(w http.ResponseWriter, r *http.Request) {
		list := store.ListMachineTypes
		if r.URL.Query().Get("includeDisabled") == "true" {
			list = store.ListAllMachineTypes
		}
		machineTypes, err := list(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "MACHINE_TYPES_UNAVAILABLE", "failed to list machine types")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": machineTypes})
	})

	// Whether users may enter a VM size instead of picking a machine type, and up to which size.
	router.Get("/api/v1/machine-types/custom", func(w http.ResponseWriter, r *http.Request) {
		settings, err := store.GetCustomMachineTypeSettings(r.Context())
		if err != nil {
			log.Printf("get custom machine type settings: %v", err)
			writeError(w, http.StatusInternalServerError, "MACHINE_TYPES_UNAVAILABLE", "failed to read the custom machine type settings")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": settings})
	})

	router.Get("/api/v1/preflight", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		result, err := statusReader.GetPreflight(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "PREFLIGHT_UNAVAILABLE", "failed to run preflight checks")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": result})
	})

	registerProjectUsage(router, store)

	router.Get("/api/v1/projects/{projectID}/images", func(w http.ResponseWriter, r *http.Request) {
		images, err := store.ListImages(r.Context(), chi.URLParam(r, "projectID"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "IMAGES_UNAVAILABLE", "failed to list images")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": images})
	})

	router.Post("/api/v1/projects/{projectID}/images", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		createImage(w, r, deps.ImageProber, deps.ImageCache != nil, func(ctx context.Context, input domain.CreateImageInput) (domain.Image, error) {
			return store.CreateImage(ctx, projectID, input)
		}, func(request imageRequest) {
			createImageFromSnapshot(w, r, store, provisioner, deps.SnapshotStateReader, vmLocks, projectID, request)
		}, func(request imageRequest) {
			registerUpload(w, r, deps, store, &projectID, request)
		})
	})

	router.Put("/api/v1/projects/{projectID}/images/{imageID}/upload", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		receiveUpload(w, r, deps, store, func(ctx context.Context) ([]domain.Image, error) {
			return store.ListImages(ctx, projectID)
		}, "project")
	})

	// A public image is not deletable here: DeleteImage only matches the project's own images.
	router.Delete("/api/v1/projects/{projectID}/images/{imageID}", func(w http.ResponseWriter, r *http.Request) {
		imageID := chi.URLParam(r, "imageID")
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		err := store.DeleteImage(r.Context(), chi.URLParam(r, "projectID"), imageID, createdAt, func() {
			deleteImageCache(r.Context(), deps.ImageCache, imageID)
		})
		writeImageDeleteResult(w, imageID, err)
	})

	// Public images. Only admins get to /api/v1/admin (WithAccounts).
	registerMachineTypeRoutes(router, store)
	registerHostRoutes(router, store, deps.Hosts, deps.HostUsage)
	registerHostUsageRoutes(router, deps.HostUsage)
	registerStorageRoutes(router, deps.Storage, deps.Storages)
	registerVMMoveRoutes(router, vmMoveRoutes{store, statusReader, deps.SnapshotStateReader, deps.VolumeStateReader, deps.VolumeGrowth, deps.Hosts, deps.VMMoves, vmLocks})

	router.Get("/api/v1/admin/images", func(w http.ResponseWriter, r *http.Request) {
		images, err := store.ListPublicImages(r.Context())
		if err != nil {
			log.Printf("list public images: %v", err)
			writeError(w, http.StatusInternalServerError, "IMAGES_UNAVAILABLE", "failed to list public images")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": images})
	})

	router.Post("/api/v1/admin/images", func(w http.ResponseWriter, r *http.Request) {
		createImage(w, r, deps.ImageProber, deps.ImageCache != nil, store.CreatePublicImage, nil, func(request imageRequest) {
			registerUpload(w, r, deps, store, nil, request)
		})
	})

	router.Put("/api/v1/admin/images/{imageID}/upload", func(w http.ResponseWriter, r *http.Request) {
		receiveUpload(w, r, deps, store, store.ListPublicImages, "public")
	})

	router.Delete("/api/v1/admin/images/{imageID}", func(w http.ResponseWriter, r *http.Request) {
		imageID := chi.URLParam(r, "imageID")
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		err := store.DeletePublicImage(r.Context(), imageID, createdAt, func() {
			deleteImageCache(r.Context(), deps.ImageCache, imageID)
		})
		writeImageDeleteResult(w, imageID, err)
	})

	router.Get("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, r *http.Request) {
		vms, err := store.ListVirtualMachines(r.Context(), chi.URLParam(r, "projectID"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "VMS_UNAVAILABLE", "failed to list virtual machines")
			return
		}
		// One limit for all that is read of the cluster here.
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		vms = settleVMReverts(ctx, store, provisioner, deps.SnapshotStateReader, vmLocks, chi.URLParam(r, "projectID"), vms)
		settleMedia(ctx, store, provisioner, deps.SnapshotStateReader, vmLocks, withMediaCopies(vms))
		showVMStatuses(ctx, statusReader, chi.URLParam(r, "projectID"), vms)
		if len(vms) > 0 && deps.NetworkStatusReader != nil {
			ips, err := deps.NetworkStatusReader.VirtualMachineIPs(ctx, chi.URLParam(r, "projectID"))
			if err != nil { // the list is still useful without them
				log.Printf("read VM addresses of %s: %v", chi.URLParam(r, "projectID"), err)
			}
			for i := range vms {
				vms[i].PrivateIP = ips[vms[i].ID]
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": vms})
	})

	router.Get("/api/v1/projects/{projectID}/vms/{vmID}", func(w http.ResponseWriter, r *http.Request) {
		vm, err := store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		// The console stops asking for a VM that is not there, so only one that is not there is a 404.
		if err != nil && !errors.Is(err, storepkg.ErrNotFound) {
			log.Printf("read VM %s: %v", chi.URLParam(r, "vmID"), err)
			writeError(w, http.StatusInternalServerError, "VM_DETAIL_UNAVAILABLE", "failed to read virtual machine detail")
			return
		}
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		readCtx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		if settled := settleVMReverts(readCtx, store, provisioner, deps.SnapshotStateReader, vmLocks, vm.ProjectID, []domain.VirtualMachine{vm}); len(settled) == 1 {
			vm = settled[0]
		}
		detail, err := statusReader.GetVirtualMachineDetail(readCtx, vm)
		if err != nil {
			// What the database has is still useful.
			log.Printf("read VM %s in the cluster: %v", vm.ID, err)
			detail = domain.VirtualMachineDetail{VirtualMachine: vm, RuntimeStatus: statusUnknown, Events: []domain.RuntimeEvent{}, StateUnread: true}
			detail.VirtualMachine.Status = statusUnknown
		}
		if vm.RevertingTo != "" {
			detail.RuntimeStatus, detail.VirtualMachine.Status = vmReverting, vmReverting
		}
		if vm.Status == domain.VirtualMachineDeleting {
			detail.RuntimeStatus, detail.VirtualMachine.Status = vm.Status, vm.Status
		}
		if deps.VMMoves != nil {
			if _, detail.Moving, err = deps.VMMoves.Store.VMMoving(r.Context(), vm.ID); err != nil {
				log.Printf("vm %s: read whether it is being moved: %v", vm.ID, err)
			}
		}
		nameFailedDisk(r.Context(), store, vm, detail.FailedDisk)
		attachVirtualMachineNetwork(r.Context(), store, dns, vm, &detail)
		detail.SecurityGroups, err = store.ListVirtualMachineSecurityGroups(r.Context(), vm.ProjectID, vm.ID)
		if err != nil {
			// An empty list would say the VM is open to everything.
			log.Printf("vm %s: read security groups: %v", vm.ID, err)
			writeError(w, http.StatusInternalServerError, "VM_DETAIL_UNAVAILABLE", "failed to read virtual machine detail")
			return
		}
		detail.Media = mediaOf(vm, settleMedia(readCtx, store, provisioner, deps.SnapshotStateReader, vmLocks, []domain.VirtualMachine{vm}))
		if f, err := store.GetFloatingIPOfTarget(r.Context(), vm.ProjectID, domain.FloatingIPTargetVM, vm.ID); err == nil {
			detail.FloatingIP = &domain.FloatingIPRef{ID: f.ID, Address: f.Address}
		} else if !errors.Is(err, storepkg.ErrNotFound) {
			log.Printf("vm %s: read floating ip: %v", vm.ID, err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": detail})
	})

	router.Post("/api/v1/projects/{projectID}/vms", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Name          string              `json:"name"`
			ImageID       string              `json:"imageId"`
			MachineTypeID string              `json:"machineTypeId"`
			Custom        *domain.MachineSize `json:"custom"`
			SubnetID      string              `json:"subnetId"`
			// PrivateIP is an address in the subnet; empty leaves it to the network.
			PrivateIP string `json:"privateIp"`
			// SecurityGroupIDs are groups in the subnet's VPC; empty attaches its default group.
			SecurityGroupIDs []string                   `json:"securityGroupIds"`
			CloudInit        *domain.CloudInitConfig    `json:"cloudInit"`
			Volumes          []domain.CreateVolumeInput `json:"volumes"`
			// MountVolumes has the first boot format the new volumes and mount them under /mnt; it needs cloud-init.
			MountVolumes bool `json:"mountVolumes"`
			// Boot installs from an ISO onto a blank root disk, in place of imageId.
			Boot *struct {
				ISO       string `json:"iso"`
				DriverISO string `json:"driverIso"`
				OSType    string `json:"osType"`
			} `json:"boot"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		request.MachineTypeID = strings.TrimSpace(request.MachineTypeID)
		var boot *domain.BootFromISO
		if request.Boot != nil {
			if request.CloudInit != nil && request.CloudInit.KeyPairID != "" {
				writeKeyPairUnsupported(w)
				return
			}
			boot = &domain.BootFromISO{ISO: strings.TrimSpace(request.Boot.ISO), DriverISO: strings.TrimSpace(request.Boot.DriverISO), OSType: request.Boot.OSType}
			request.CloudInit = nil // an installer sets up its own accounts
		}
		imageGiven := request.ImageID != ""
		if boot != nil {
			// Exactly one of the two, and a driver ISO other than the install ISO.
			imageGiven = request.ImageID == "" && boot.ISO != "" && (boot.DriverISO == "" || boot.DriverISO != boot.ISO)
		}
		if request.Name == "" || !imageGiven || (request.MachineTypeID == "") == (request.Custom == nil) {
			writeError(w, http.StatusBadRequest, "INVALID_VM_REQUEST", "name, either imageId or boot.iso, and either machineTypeId or custom are required")
			return
		}
		// The user name goes into cloud-init user data, useradd and chpasswd unquoted, so take only a plain
		// Linux user name.
		if request.CloudInit != nil {
			if name := strings.TrimSpace(request.CloudInit.Username); name != "" && !linuxUsername.MatchString(name) {
				writeError(w, http.StatusBadRequest, "INVALID_USERNAME", "username must be lowercase letters, digits, _ or -, start with a letter or _, and be at most 32 characters")
				return
			}
			if request.CloudInit.KeyPairID != "" && strings.TrimSpace(request.CloudInit.SSHPublicKey) != "" {
				writeError(w, http.StatusBadRequest, "INVALID_VM_REQUEST", "cloudInit takes either keyPairId or sshPublicKey")
				return
			}
			// Hashing takes longer the longer it is.
			if len(request.CloudInit.Password) > maxVMPassword {
				writeError(w, http.StatusBadRequest, "VM_PASSWORD_TOO_LONG", "password must be at most 128 bytes")
				return
			}
			keys, err := domain.ParseSSHPublicKeys(request.CloudInit.SSHPublicKey)
			if bad := (domain.SSHKeyLineError{}); errors.As(err, &bad) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "INVALID_SSH_KEY", "message": bad.Error(), "line": bad.Line}})
				return
			}
			request.CloudInit.SSHPublicKey = strings.Join(keys, "\n")
		}
		if err := checkNewVolumes(request.Volumes); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_VOLUME_REQUEST", err.Error())
			return
		}
		if request.MountVolumes && !mountableImage(r.Context(), store, chi.URLParam(r, "projectID"), request.ImageID, boot) {
			writeError(w, http.StatusBadRequest, "VOLUME_MOUNT_UNSUPPORTED", "volumes are mounted through cloud-init, which an iso install and a windows image do not run")
			return
		}
		if request.MountVolumes && request.CloudInit == nil {
			request.CloudInit = &domain.CloudInitConfig{} // the user data that mounts them
		}
		request.SubnetID = strings.TrimSpace(request.SubnetID)
		if request.SubnetID != "" && deps.VPCNetworkingUnavailable {
			writeError(w, http.StatusConflict, "VPC_NETWORKING_UNAVAILABLE", "this cluster has no VPC networking; create the VM on the default network")
			return
		}
		// The default network is only for clusters without VPC networking.
		if request.SubnetID == "" && !deps.VPCNetworkingUnavailable {
			writeError(w, http.StatusBadRequest, "SUBNET_REQUIRED", "subnetId is required")
			return
		}
		request.PrivateIP = strings.TrimSpace(request.PrivateIP)
		if request.PrivateIP != "" && request.SubnetID == "" {
			writeError(w, http.StatusBadRequest, "INVALID_PRIVATE_IP", "privateIp needs a subnetId")
			return
		}
		projectID := chi.URLParam(r, "projectID")
		// Until the VM is in the cluster nobody deletes it: that would remove nothing there, and then the VM comes.
		unlockVM, ok := lockVM(w, r, vmLocks, projectID, storepkg.VirtualMachineID(projectID, request.Name))
		if !ok {
			return
		}
		defer unlockVM()
		releaseIP := func() {} // for when there will be no VM record
		if request.SubnetID != "" {
			// Hold the VPC lock until the VM is in the cluster, so a change to its security groups cannot come
			// in between and be overwritten.
			subnet, err := store.GetSubnet(r.Context(), projectID, request.SubnetID)
			if errors.Is(err, storepkg.ErrNotFound) {
				writeError(w, http.StatusBadRequest, "INVALID_SUBNET", "subnetId not found in this project")
				return
			}
			if err != nil {
				log.Printf("create virtual machine: read subnet %s: %v", request.SubnetID, err)
				writeError(w, http.StatusInternalServerError, "VM_CREATE_FAILED", "failed to create virtual machine")
				return
			}
			unlock, err := locks.lock(r.Context(), vpcLock(subnet.NetworkID))
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
				return
			}
			defer unlock()
			if apiErr := refuseUnusableSubnet(r.Context(), deps, subnet); apiErr != nil {
				apiErr.write(w)
				return
			}
			if request.PrivateIP != "" {
				if apiErr := reservePrivateIP(r.Context(), deps, store, networkProvisioner, subnet, request.PrivateIP); apiErr != nil {
					apiErr.write(w)
					return
				}
				releaseIP = func() { releasePrivateIP(r.Context(), networkProvisioner, subnet, request.PrivateIP) }
			}
		}
		// The VM's new volumes exist before the VM so it can be created with them attached. Any failure
		// below removes them again; the VM record stays as it always has.
		// From here on what is made must be finished or removed again, also when the client leaves meanwhile.
		ctx := context.WithoutCancel(r.Context())
		user, _ := CurrentUser(ctx)
		input := domain.CreateVirtualMachineInput{
			RequestedBy:      user.ID,
			Name:             request.Name,
			ImageID:          request.ImageID,
			MachineTypeID:    request.MachineTypeID,
			Custom:           request.Custom,
			SubnetID:         request.SubnetID,
			PrivateIP:        request.PrivateIP,
			SecurityGroupIDs: request.SecurityGroupIDs,
			CloudInit:        request.CloudInit,
			Boot:             boot,
		}
		if len(request.Volumes) > 0 {
			if err := store.CheckVirtualMachineQuota(ctx, projectID, input, request.Volumes); err != nil {
				releaseIP()
				writeVolumeError(w, 0, err)
				return
			}
		}
		newVolumes, code, err := createVolumes(ctx, store, provisioner, vmLocks, projectID, request.Volumes)
		if err != nil {
			releaseIP()
			writeVolumeError(w, code, err)
			return
		}
		plan, err := store.CreateVirtualMachine(ctx, projectID, input)
		if err != nil {
			removeVolumes(ctx, store, provisioner, newVolumes)
			if !errors.Is(err, storepkg.ErrPrivateIPTaken) { // then it is another VM's
				releaseIP()
			}
			switch {
			case writeQuotaError(w, err):
			case errors.Is(err, storepkg.ErrNotFound):
				writeError(w, http.StatusBadRequest, "INVALID_SUBNET", "subnetId not found in this project")
			case errors.Is(err, storepkg.ErrPrivateIPTaken):
				errPrivateIPInUse.write(w)
			case errors.Is(err, storepkg.ErrSecurityGroupUnknown):
				writeError(w, http.StatusBadRequest, "INVALID_SECURITY_GROUP", "securityGroupIds must be security groups in the vpc of subnetId")
			case errors.Is(err, storepkg.ErrVirtualMachineNameTaken):
				writeError(w, http.StatusConflict, "VM_NAME_TAKEN", "a virtual machine with this name already exists")
			case errors.Is(err, storepkg.ErrImageNotFound):
				writeError(w, http.StatusBadRequest, "INVALID_IMAGE", "imageId not found in this project")
			case errors.Is(err, storepkg.ErrKeyPairNotFound):
				writeError(w, http.StatusBadRequest, "KEY_PAIR_NOT_FOUND", "you have no key pair cloudInit.keyPairId")
			case errors.Is(err, storepkg.ErrKeyPairUnsupported):
				writeKeyPairUnsupported(w)
			case errors.Is(err, storepkg.ErrCloudInitUnsupported):
				writeError(w, http.StatusBadRequest, "CLOUD_INIT_UNSUPPORTED", err.Error())
			case errors.Is(err, storepkg.ErrImageIsISO):
				writeError(w, http.StatusBadRequest, "IMAGE_IS_ISO", "an install iso cannot be a virtual machine's disk")
			case errors.Is(err, storepkg.ErrImageNotISO):
				writeError(w, http.StatusBadRequest, "IMAGE_NOT_ISO", "boot.iso and boot.driverIso must be iso images")
			case errors.Is(err, storepkg.ErrImageOSTypeInvalid):
				writeError(w, http.StatusBadRequest, "IMAGE_OS_TYPE_INVALID", "osType must be linux or windows")
			case errors.Is(err, storepkg.ErrImageDeleting):
				writeError(w, http.StatusConflict, "IMAGE_DELETING", "the image is being deleted")
			case errors.Is(err, storepkg.ErrImageNotReady):
				writeError(w, http.StatusConflict, "IMAGE_NOT_READY", "image has not finished importing")
			case errors.Is(err, storepkg.ErrMachineTypeNotFound):
				writeError(w, http.StatusBadRequest, "INVALID_MACHINE_TYPE", "machineTypeId not found or disabled")
			case errors.Is(err, storepkg.ErrMachineTypeDiskTooSmall):
				writeError(w, http.StatusBadRequest, "MACHINE_TYPE_DISK_TOO_SMALL", "the root disk is smaller than the image; pick a larger machine type or disk")
			case errors.Is(err, storepkg.ErrCustomMachineTypeDisabled):
				writeError(w, http.StatusForbidden, "CUSTOM_MACHINE_TYPE_DISABLED", "entering a VM size is not allowed; pick a machine type")
			case errors.Is(err, storepkg.ErrCustomMachineTypeOutOfRange):
				writeError(w, http.StatusBadRequest, "CUSTOM_MACHINE_TYPE_OUT_OF_RANGE", err.Error())
			default:
				log.Printf("create virtual machine %q in project %s: %v", request.Name, chi.URLParam(r, "projectID"), err)
				writeError(w, http.StatusInternalServerError, "VM_CREATE_FAILED", "failed to create virtual machine")
			}
			return
		}
		for i := range newVolumes {
			if err := store.AttachVolume(ctx, projectID, newVolumes[i].ID, plan.VirtualMachine.ID); err != nil {
				log.Printf("attach new volume %s to %s: %v", newVolumes[i].ID, plan.VirtualMachine.ID, err)
				removeVolumes(ctx, store, provisioner, newVolumes)
				writeError(w, http.StatusInternalServerError, "VM_CREATE_FAILED", "failed to attach the new volumes")
				return
			}
			newVolumes[i].VMID = plan.VirtualMachine.ID
		}
		plan.Volumes = newVolumes
		plan.MountVolumes = request.MountVolumes && len(newVolumes) > 0
		if plan.Subnet != nil && deps.VPCDNS {
			// Without a server yet the VM starts with the outside servers; the sync loop changes it later.
			_, err := store.GetVPCDNS(ctx, plan.Subnet.NetworkID)
			plan.VPCDNS = err == nil
		}
		if provisioner != nil {
			if err := provisioner.CreateVirtualMachine(ctx, plan); err != nil {
				removeVolumes(ctx, store, provisioner, newVolumes)
				log.Printf("provision virtual machine %s: %v", plan.VirtualMachine.ID, err)
				writeError(w, http.StatusBadGateway, "VM_PROVISION_FAILED", "failed to provision virtual machine")
				return
			}
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": plan.VirtualMachine})
	})

	router.Delete("/api/v1/projects/{projectID}/vms/{vmID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		vmID := chi.URLParam(r, "vmID")
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		// Wait for volume attaches and detaches on this VM to finish first.
		// Take the VM lock before the floating IP's VPC lock; no path takes them the other way round.
		unlockVM, ok := lockVM(w, r, vmLocks, projectID, vmID)
		if !ok {
			return
		}
		defer unlockVM()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseRecreated(w, createdAt, vm.CreatedAt) {
			return
		}
		if vm.Status != domain.VirtualMachineDeleting && (!refuseWhileVMReverting(w, vm) || !refuseWhileRootSnapshotting(w, r, store, deps.SnapshotStateReader, vm)) {
			return
		}
		going, ok := volumesGoingWithVM(w, r, store, deps.SnapshotStateReader, vm)
		if !ok {
			return
		}
		// The load balancers go first, as taking the VM out of them can be undone when a later step fails.
		unlock, keepVM, apiErr := floatingIPs.lockForDelete(r.Context(), vm, loadBalancers)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		defer unlock()
		ctx, cancel := changeContext(r)
		defer cancel()
		if vm.Status != domain.VirtualMachineDeleting {
			provisioner.RootDisksUnknown(ctx, vm)
		}
		deleteErr := provisioner.DeleteVirtualMachine(ctx, vm)
		disksLeft := errors.Is(deleteErr, domain.ErrVMDisksLeft)
		if deleteErr != nil && !disksLeft {
			keepVM()
			writeError(w, http.StatusBadGateway, "VM_DELETE_FAILED", "failed to delete virtual machine resources")
			return
		}
		// The row stays until the cluster lets the VM go, which a guest that does not shut down can hold up. The mark
		// has time of its own: a disk delete may have used all of ctx, and a VM left unmarked has no loop to finish it.
		markCtx, cancelMark := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelMark()
		if err := store.MarkVirtualMachineDeleting(markCtx, projectID, vmID, going); err != nil {
			writeError(w, http.StatusInternalServerError, "VM_RECORD_DELETE_FAILED", "failed to delete virtual machine record")
			return
		}
		vm.Status = domain.VirtualMachineDeleting
		if disksLeft {
			// The VM is going; the loop deletes the disks left, and the row after them.
			log.Printf("vm %s: delete: %v", vm.ID, deleteErr)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		left, err := vmDeleteParts{store, statusReader, networkProvisioner, provisioner, deps.SnapshotStateReader, deps.VolumeStateReader}.finish(ctx, vm)
		gone := err == nil && len(left) == 0
		if err != nil {
			log.Printf("vm %s: finish delete: %v", vm.ID, err) // the loop tries again
		}
		if !gone {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	router.Post("/api/v1/projects/{projectID}/vms/{vmID}/start", func(w http.ResponseWriter, r *http.Request) {
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		vm, err := store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		// Under the VM's lock, so a snapshot of its volumes cannot begin between the check and the start.
		unlockVM, ok := lockVM(w, r, vmLocks, vm.ProjectID, vm.ID)
		if !ok {
			return
		}
		defer unlockVM()
		attached, err := store.ListVolumesOfVM(r.Context(), vm.ProjectID, vm.ID)
		if err != nil {
			writeVolumeError(w, 0, err)
			return
		}
		volumeIDs := make([]string, len(attached))
		for i, v := range attached {
			volumeIDs[i] = v.ID
		}
		if !refuseWhileSnapshotting(w, r, store, deps.SnapshotStateReader, vm.ProjectID, volumeIDs) {
			return
		}
		// Read again under the lock: a revert may have begun while this request waited.
		if vm, err = store.GetVirtualMachine(r.Context(), vm.ProjectID, vm.ID); err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseRecreated(w, createdAt, vm.CreatedAt) {
			return
		}
		if !refuseWhileVMReverting(w, vm) || !refuseWhileRootSnapshotting(w, r, store, deps.SnapshotStateReader, vm) {
			return
		}
		if !deps.VMMoves.refuseRestarting(w, r, vm.ID) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		if !refuseStart(ctx, w, store, statusReader, vm) {
			return
		}
		if err := provisioner.StartVirtualMachine(r.Context(), vm); err != nil {
			writeError(w, http.StatusBadGateway, "VM_START_FAILED", "failed to start virtual machine")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	router.Post("/api/v1/projects/{projectID}/vms/{vmID}/stop", func(w http.ResponseWriter, r *http.Request) {
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlockVM, ok := lockVMBriefly(w, r, vmLocks, projectID, vmID)
		if !ok {
			return
		}
		defer unlockVM()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseRecreated(w, createdAt, vm.CreatedAt) {
			return
		}
		if !refuseWhileVMDeleting(w, vm) {
			return
		}
		if !deps.VMMoves.userStops(w, r, vm.ID) {
			return
		}
		if err := provisioner.StopVirtualMachine(r.Context(), vm); err != nil {
			writeError(w, http.StatusBadGateway, "VM_STOP_FAILED", "failed to stop virtual machine")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	// Stops a VM without waiting for its guest, as pulling the power: unsaved data in the guest is lost.
	router.Post("/api/v1/projects/{projectID}/vms/{vmID}/force-stop", func(w http.ResponseWriter, r *http.Request) {
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		// One being deleted waits for nothing: the delete holds the lock time and again, and may only end by this.
		if err == nil && vm.Status != domain.VirtualMachineDeleting {
			unlockVM, ok := lockVMBriefly(w, r, vmLocks, projectID, vmID)
			if !ok {
				return
			}
			defer unlockVM()
			vm, err = store.GetVirtualMachine(r.Context(), projectID, vmID)
		}
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseRecreated(w, createdAt, vm.CreatedAt) {
			return
		}
		if !deps.VMMoves.userStops(w, r, vm.ID) {
			return
		}
		if err := provisioner.ForceStopVirtualMachine(r.Context(), vm); err != nil {
			log.Printf("force stop %s: %v", vm.ID, err)
			writeError(w, http.StatusBadGateway, "VM_FORCE_STOP_FAILED", "failed to force stop virtual machine")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	router.Post("/api/v1/projects/{projectID}/vms/{vmID}/restart", func(w http.ResponseWriter, r *http.Request) {
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlockVM, ok := lockVMBriefly(w, r, vmLocks, projectID, vmID)
		if !ok {
			return
		}
		defer unlockVM()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if refuseRecreated(w, createdAt, vm.CreatedAt) {
			return
		}
		if !refuseWhileVMDeleting(w, vm) {
			return
		}
		if !deps.VMMoves.refuseRestarting(w, r, vm.ID) {
			return
		}
		status, err := statusReader.GetVirtualMachineStatus(r.Context(), vm)
		if err != nil {
			log.Printf("restart %s: read status: %v", vm.ID, err)
			writeError(w, http.StatusInternalServerError, "VM_STATUS_UNAVAILABLE", "failed to read virtual machine status")
			return
		}
		if status != "Running" {
			writeError(w, http.StatusConflict, "VM_NOT_RUNNING", "only a running virtual machine can be restarted")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		if !refuseTurningOff(ctx, w, store, statusReader, vm) {
			return
		}
		if err := provisioner.RestartVirtualMachine(r.Context(), vm); err != nil {
			if errors.Is(err, kubevirt.ErrVirtualMachineNotRunning) {
				writeError(w, http.StatusConflict, "VM_NOT_RUNNING", "only a running virtual machine can be restarted")
				return
			}
			log.Printf("restart %s: %v", vm.ID, err)
			writeError(w, http.StatusBadGateway, "VM_RESTART_FAILED", "failed to restart virtual machine")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	router.Get("/api/v1/projects/{projectID}/vms/{vmID}/console/log", func(w http.ResponseWriter, r *http.Request) {
		vm, err := store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if deps.BootLogReader == nil {
			writeError(w, http.StatusNotImplemented, "BOOT_LOG_NOT_CONFIGURED", "boot logs are not available without KubeVirt")
			return
		}
		bootLog, err := deps.BootLogReader.BootLog(r.Context(), vm.ID)
		if err != nil {
			if errors.Is(err, kubevirt.ErrBootLogUnavailable) {
				writeError(w, http.StatusConflict, "BOOT_LOG_UNAVAILABLE", "the virtual machine is not running")
				return
			}
			log.Printf("boot log %s: %v", vm.ID, err)
			writeError(w, http.StatusBadGateway, "BOOT_LOG_FAILED", "failed to read the boot log")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"log": bootLog}})
	})

	router.Get("/api/v1/projects/{projectID}/vms/{vmID}/console", func(w http.ResponseWriter, r *http.Request) {
		vm, err := store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		open, err := statusReader.VirtualMachineConsoleOpen(ctx, vm)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "VM_CONSOLE_UNAVAILABLE", "failed to read console capability")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": map[string]any{
				"available":   open,
				"inUse":       consoleStreamer.ConsoleInUse(vm.ID),
				"screenInUse": consoleStreamer.ScreenInUse(vm.ID),
				"message":     "KubeVirt console streaming is available while the VM is running",
			},
		})
	})

	// streamWhileRunning relays a running VM's serial console or screen with stream.
	streamWhileRunning := func(stream func(http.ResponseWriter, *http.Request, domain.VirtualMachine) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			vm, err := store.GetVirtualMachine(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID"))
			if err != nil {
				writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
			defer cancel()
			open, err := statusReader.VirtualMachineConsoleOpen(ctx, vm)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "VM_CONSOLE_UNAVAILABLE", "failed to read console capability")
				return
			}
			if !open {
				writeError(w, http.StatusConflict, "VM_CONSOLE_UNAVAILABLE", "virtual machine console is available only while the VM is running")
				return
			}
			if err := stream(w, r, vm); err != nil {
				writeError(w, http.StatusBadGateway, "VM_CONSOLE_STREAM_FAILED", "failed to stream virtual machine console")
				return
			}
		}
	}
	router.With(ownPages).Get("/api/v1/projects/{projectID}/vms/{vmID}/console/stream", streamWhileRunning(consoleStreamer.StreamVirtualMachineConsole))
	router.With(ownPages).Get("/api/v1/projects/{projectID}/vms/{vmID}/vnc", streamWhileRunning(consoleStreamer.StreamVirtualMachineScreen))

	registerVolumeRoutes(router, store, provisioner, deps.VolumeStateReader, deps.SnapshotStateReader, deps.VMMoves, vmLocks)
	registerVolumeGrowthRoute(router, store, provisioner, deps.VolumeStateReader, deps.VolumeGrowth, deps.VMMoves, vmLocks)
	registerRootDiskGrowthRoute(router, store, provisioner, statusReader, deps.VolumeGrowth, deps.VMMoves, vmLocks)
	registerSnapshotRoutes(router, store, provisioner, deps.SnapshotStateReader, deps.VolumeStateReader, vmLocks)
	registerRevertRoutes(router, store, provisioner, deps.VolumeStateReader, deps.SnapshotStateReader, vmLocks)
	registerVMRevertRoutes(router, store, provisioner, deps.SnapshotStateReader, vmLocks)
	registerCDROMRoutes(router, store, provisioner, deps.SnapshotStateReader, vmLocks)
	registerVMUsageRoutes(router, store, deps.VMUsage)
	registerMediaRoutes(router, store, provisioner, deps.SnapshotStateReader, deps.VMMoves, vmLocks)

	router.Get("/api/v1/projects/{projectID}/networks", func(w http.ResponseWriter, r *http.Request) {
		networks, err := store.ListNetworks(r.Context(), chi.URLParam(r, "projectID"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "NETWORKS_UNAVAILABLE", "failed to list networks")
			return
		}
		showStatuses(r.Context(), deps, networks, liveNetworkStatus)
		writeJSON(w, http.StatusOK, map[string]any{"data": networks})
	})

	router.Post("/api/v1/projects/{projectID}/networks", func(w http.ResponseWriter, r *http.Request) {
		if refuseWithoutVPCNetworking(w, deps) {
			return
		}
		projectID := chi.URLParam(r, "projectID")
		var request struct {
			Name string `json:"name"`
			CIDR string `json:"cidr"`
			// Subnets are created with the VPC: if one fails, the VPC and the subnets made before it are removed.
			Subnets []subnetRequest `json:"subnets"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		request.Name = strings.TrimSpace(request.Name)
		if request.Name == "" || request.CIDR == "" {
			writeError(w, http.StatusBadRequest, "INVALID_NETWORK_REQUEST", "name and cidr are required")
			return
		}
		cidr, err := storepkg.NormalizeNetworkCIDR(request.CIDR)
		if err != nil {
			writeError(w, http.StatusBadRequest, "NETWORK_CIDR_INVALID", "vpc cidr must be a private ipv4 range from /16 to /28")
			return
		}
		if reserved, ok := overlappingReservedCIDR(cidr, deps.ReservedCIDRs); ok {
			writeError(w, http.StatusBadRequest, "NETWORK_CIDR_RESERVED", "vpc cidr overlaps the cluster range "+reserved)
			return
		}
		if apiErr := checkSubnetPlan(cidr, request.Subnets); apiErr != nil {
			apiErr.write(w)
			return
		}
		for _, s := range request.Subnets {
			if s.Type == "public" {
				if !publicSubnetsAvailable(r.Context(), deps) {
					refusePublicSubnet(w)
					return
				}
				break
			}
		}
		network, err := store.CreateNetwork(r.Context(), projectID, request.Name, cidr)
		if err != nil {
			if errors.Is(err, storepkg.ErrNetworkNameTaken) {
				writeError(w, http.StatusConflict, "NETWORK_NAME_TAKEN", "a vpc with this name already exists")
				return
			}
			writeError(w, http.StatusInternalServerError, "NETWORK_CREATE_FAILED", "failed to create network")
			return
		}
		// Hold the VPC lock from the moment it exists, so no subnet request gets in before its subnets.
		unlock, err := locks.lock(r.Context(), vpcLock(network.ID))
		if err != nil {
			_, _ = store.DeleteNetwork(context.WithoutCancel(r.Context()), projectID, network.ID, nil)
			writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
			return
		}
		defer unlock()
		// Somebody who saw it in the list may have deleted it before the lock was taken.
		if _, err := store.GetNetwork(r.Context(), projectID, network.ID); errors.Is(err, storepkg.ErrNotFound) {
			writeError(w, http.StatusNotFound, "NETWORK_NOT_FOUND", "the vpc was deleted while it was being created")
			return
		}
		failed := func() {
			message := "failed to provision network"
			if !rollbackNetwork(context.WithoutCancel(r.Context()), store, networkProvisioner, network, nil) {
				message += "; " + vpcStays
			}
			writeError(w, http.StatusBadGateway, "NETWORK_PROVISION_FAILED", message)
		}
		if err := networkProvisioner.CreateNetwork(r.Context(), network); err != nil {
			log.Printf("provision vpc %s: %v", network.ID, err)
			failed()
			return
		}
		// VMs get the default group, so it must be in the cluster before the first one.
		if err := applyNetworkSecurityGroups(r.Context(), store, networkProvisioner, network); err != nil {
			log.Printf("apply security groups of vpc %s: %v", network.ID, err)
			failed()
			return
		}
		subnets := []domain.Subnet{}
		for _, subnetRequest := range request.Subnets {
			subnet, apiErr := createSubnet(r.Context(), store, networkProvisioner, network, subnetRequest)
			if apiErr != nil {
				// The client may be gone; finish removing what was made either way.
				outcome := "the vpc was not created"
				if !rollbackNetwork(context.WithoutCancel(r.Context()), store, networkProvisioner, network, subnets) {
					outcome = vpcStays
				}
				apiErr.message = fmt.Sprintf("subnet %s: %s; %s", subnetRequest.Name, apiErr.message, outcome)
				apiErr.write(w)
				return
			}
			subnets = append(subnets, subnet)
		}
		if len(subnets) > 0 {
			dns.ensureLater(r.Context(), network)
		}
		writeJSON(w, http.StatusCreated, map[string]any{"data": struct {
			domain.Network
			Subnets []domain.Subnet `json:"subnets"`
		}{network, subnets}})
	})

	router.Delete("/api/v1/projects/{projectID}/networks/{networkID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		networkID := chi.URLParam(r, "networkID")
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		network, err := store.GetNetwork(r.Context(), projectID, networkID)
		if err != nil {
			writeNetworkLookupError(w, err)
			return
		}
		unlock, err := locks.lock(r.Context(), vpcLock(network.ID))
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
			return
		}
		defer unlock()
		// Read again under the lock: another may have taken its place while this request waited.
		if network, err = store.GetNetwork(r.Context(), projectID, networkID); err != nil {
			writeNetworkLookupError(w, err)
			return
		}
		if refuseRecreated(w, createdAt, network.CreatedAt) {
			return
		}
		groups, err := store.ListSecurityGroups(r.Context(), projectID, networkID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "NETWORK_DELETE_FAILED", "failed to delete network")
			return
		}
		// With no subnet left no VM is left either, but a deleted one may still be shutting down.
		subnets, err := store.ListSubnets(r.Context(), projectID, networkID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "NETWORK_DELETE_FAILED", "failed to delete network")
			return
		}
		if len(subnets) == 0 && refuseWhileVMStops(r.Context(), w, deps, projectID, groups,
			"NETWORK_VM_STOPPING", "a deleted virtual machine of this vpc is still shutting down; try again shortly") {
			return
		}
		ctx, cancel := changeContext(r)
		defer cancel()
		var clusterErr error
		if _, err := store.DeleteNetwork(ctx, projectID, networkID, func() error {
			clusterErr = networkProvisioner.DeleteNetwork(ctx, network)
			return clusterErr
		}); err != nil {
			switch {
			case clusterErr != nil:
				log.Printf("delete vpc %s: %v", networkID, clusterErr)
				writeError(w, http.StatusBadGateway, "NETWORK_DEPROVISION_FAILED", "failed to delete network resources")
			case errors.Is(err, storepkg.ErrNotFound):
				writeError(w, http.StatusNotFound, "NETWORK_NOT_FOUND", "network was not found")
			case errors.Is(err, storepkg.ErrNetworkInUse):
				writeError(w, http.StatusConflict, "NETWORK_IN_USE", "network still has subnets")
			default:
				writeError(w, http.StatusInternalServerError, "NETWORK_DELETE_FAILED", "failed to delete network")
			}
			return
		}
		deleteSecurityGroupResources(ctx, networkProvisioner, groups)
		w.WriteHeader(http.StatusNoContent)
	})

	router.Get("/api/v1/projects/{projectID}/networks/{networkID}/subnets", func(w http.ResponseWriter, r *http.Request) {
		subnets, err := store.ListSubnets(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "networkID"))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "SUBNETS_UNAVAILABLE", "failed to list subnets")
			return
		}
		showStatuses(kubevirt.ShareGatewayReads(r.Context()), deps, subnets, liveSubnetStatus)
		writeJSON(w, http.StatusOK, map[string]any{"data": subnets})
	})

	router.Post("/api/v1/projects/{projectID}/networks/{networkID}/subnets", func(w http.ResponseWriter, r *http.Request) {
		if refuseWithoutVPCNetworking(w, deps) {
			return
		}
		projectID := chi.URLParam(r, "projectID")
		networkID := chi.URLParam(r, "networkID")
		var request subnetRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
			return
		}
		if apiErr := request.normalize(); apiErr != nil {
			apiErr.write(w)
			return
		}
		if request.Type == "public" && !publicSubnetsAvailable(r.Context(), deps) {
			refusePublicSubnet(w)
			return
		}
		network, err := store.GetNetwork(r.Context(), projectID, networkID)
		if err != nil {
			writeNetworkLookupError(w, err)
			return
		}
		unlock, err := locks.lock(r.Context(), vpcLock(network.ID))
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
			return
		}
		defer unlock()
		subnet, apiErr := createSubnet(r.Context(), store, networkProvisioner, network, request)
		if apiErr != nil {
			apiErr.write(w)
			return
		}
		dns.ensureLater(r.Context(), network)
		writeJSON(w, http.StatusCreated, map[string]any{"data": subnet})
	})

	router.Delete("/api/v1/projects/{projectID}/networks/{networkID}/subnets/{subnetID}", func(w http.ResponseWriter, r *http.Request) {
		projectID := chi.URLParam(r, "projectID")
		networkID := chi.URLParam(r, "networkID")
		subnetID := chi.URLParam(r, "subnetID")
		createdAt, ok := createdAtParam(w, r)
		if !ok {
			return
		}
		network, err := store.GetNetwork(r.Context(), projectID, networkID)
		if err != nil {
			writeNetworkLookupError(w, err)
			return
		}
		// The store rejects deleting the NAT gateway anchor while other public subnets remain, so the
		// gateway goes only with the VPC's last public subnet.
		unlock, err := locks.lock(r.Context(), vpcLock(network.ID))
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again")
			return
		}
		defer unlock()
		subnet, err := store.GetSubnet(r.Context(), projectID, subnetID)
		if err != nil {
			if errors.Is(err, storepkg.ErrNotFound) {
				writeError(w, http.StatusNotFound, "SUBNET_NOT_FOUND", "subnet was not found")
			} else {
				writeError(w, http.StatusInternalServerError, "SUBNET_LOOKUP_FAILED", "failed to look up subnet")
			}
			return
		}
		if subnet.NetworkID != networkID {
			writeError(w, http.StatusNotFound, "SUBNET_NOT_FOUND", "subnet was not found")
			return
		}
		if refuseRecreated(w, createdAt, subnet.CreatedAt) {
			return
		}
		remainingPublicSubnets, err := publicSubnetsOf(r.Context(), store, subnet, subnet.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "SUBNET_DELETE_FAILED", "failed to delete subnet")
			return
		}
		ctx, cancel := changeContext(r)
		defer cancel()
		var clusterErr error
		clusterDelete := func() error {
			clusterErr = networkProvisioner.DeleteSubnet(ctx, network.OVNVPCName, subnet, remainingPublicSubnets)
			return clusterErr
		}
		_, err = store.DeleteSubnet(ctx, projectID, subnetID, clusterDelete)
		if errors.Is(err, storepkg.ErrSubnetHostsDNS) {
			if err := dns.leave(r.Context(), network, subnet.ID); err != nil {
				log.Printf("move dns server out of subnet %s: %v", subnet.ID, err)
				writeError(w, http.StatusBadGateway, "SUBNET_DEPROVISION_FAILED", "failed to move the vpc's dns server out of the subnet")
				return
			}
			ctx, cancel = changeContext(r) // moving it may have used up the time
			defer cancel()
			_, err = store.DeleteSubnet(ctx, projectID, subnetID, clusterDelete)
		}
		if err != nil {
			switch {
			case clusterErr != nil:
				log.Printf("delete subnet %s: %v", subnetID, clusterErr)
				writeError(w, http.StatusBadGateway, "SUBNET_DEPROVISION_FAILED", "failed to delete subnet resources")
			case errors.Is(err, storepkg.ErrNotFound):
				writeError(w, http.StatusNotFound, "SUBNET_NOT_FOUND", "subnet was not found")
			case errors.Is(err, storepkg.ErrSubnetInUse):
				writeError(w, http.StatusConflict, "SUBNET_IN_USE", "subnet is still in use")
			case errors.Is(err, storepkg.ErrSubnetHasLoadBalancers):
				writeError(w, http.StatusConflict, "SUBNET_HAS_LOAD_BALANCERS", "subnet still has load balancers")
			case errors.Is(err, storepkg.ErrSubnetHasContainers):
				writeError(w, http.StatusConflict, "SUBNET_HAS_CONTAINERS", "subnet still has containers")
			case errors.Is(err, storepkg.ErrSubnetHasKubernetes):
				writeError(w, http.StatusConflict, "SUBNET_HAS_KUBERNETES_CLUSTERS", "subnet still has kubernetes clusters")
			case errors.Is(err, storepkg.ErrSubnetHostsNATGateway):
				writeError(w, http.StatusConflict, "SUBNET_HOSTS_NAT_GATEWAY", "subnet hosts the vpc nat gateway; delete the other public subnets first")
			default:
				writeError(w, http.StatusInternalServerError, "SUBNET_DELETE_FAILED", "failed to delete subnet")
			}
			return
		}
		closeToGoneSubnet(r.Context(), networkProvisioner, network)
		w.WriteHeader(http.StatusNoContent)
	})

	securityGroupRoutes{deps, store, networkProvisioner, locks}.register(router)
	floatingIPs.register(router)
	loadBalancers.register(router)
	containers := newContainerSync(store, networkProvisioner, deps.Containers, locks, deps.VPCDNS)
	containerRoutes{deps, store, networkProvisioner, locks, loadBalancers, containers}.register(router)
	kubernetes := newKubernetesSync(store, deps.Kubernetes, locks)
	kubernetesRoutes{deps, store, locks, deps.Kubernetes, kubernetes}.register(router)

	return router,
		&LoadBalancerSync{routes: loadBalancers, failures: failureLog{"load balancer sync", map[string]time.Time{}}, waited: map[string]int{}},
		&VPCDNSSync{dns: dns, vms: provisioner, failures: failureLog{"dns sync", map[string]time.Time{}}},
		containers,
		kubernetes,
		&VMDeleteSync{leftovers: leftoverLog{now: time.Now, printf: log.Printf}, store: store, provisioner: provisioner, reader: statusReader, snapshots: deps.SnapshotStateReader, volumes: deps.VolumeStateReader, network: networkProvisioner, vmLocks: vmLocks, locks: locks,
			sweepMedia: func(ctx context.Context) { sweepMedia(ctx, store, provisioner, deps.SnapshotStateReader, vmLocks) },
			failures:   failureLog{"vm delete sync", map[string]time.Time{}}},
		&SubnetGuardSync{store: store, provisioner: networkProvisioner, locks: locks, failures: failureLog{"subnet guard sync", map[string]time.Time{}}},
		&FloatingIPSync{list: deps.FloatingIPNetworks, ready: deps.NetworkStatusReader, network: networkProvisioner, locks: locks},
		&SecurityGroupSync{store: store, provisioner: networkProvisioner, locks: locks, failures: failureLog{"security group sync", map[string]time.Time{}},
			wait: 30 * time.Second, pause: 2 * time.Second}
}

func writeKeyPairUnsupported(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "KEY_PAIR_UNSUPPORTED", storepkg.ErrKeyPairUnsupported.Error())
}

// mountableImage says whether a VM made from imageID, or installed from an ISO, runs cloud-init to mount its
// volumes with. An image that cannot be read is left to the create, which answers for it.
func mountableImage(ctx context.Context, store Store, projectID, imageID string, boot *domain.BootFromISO) bool {
	if boot != nil {
		return false
	}
	images, err := store.ListImages(ctx, projectID)
	if err != nil {
		return true
	}
	for _, image := range images {
		if image.ID == imageID {
			return image.OSType != "windows" && !image.NoCloudInit
		}
	}
	return true
}

var linuxUsername = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

const maxVMPassword = 128

// writeJSON answers with value. A list in its "data" that is nil goes out as [], not as null.
func writeJSON(w http.ResponseWriter, status int, value any) {
	if body, ok := value.(map[string]any); ok {
		if data := reflect.ValueOf(body["data"]); data.Kind() == reflect.Slice && data.IsNil() {
			body["data"] = []any{}
		}
	}
	if member := forMember(w); member != nil {
		shown, err := member.withoutHosts(value)
		if err != nil {
			log.Printf("write an answer: %v", err)
			status, shown = http.StatusInternalServerError, map[string]any{"error": map[string]string{"code": "INTERNAL", "message": "the answer could not be written"}}
		}
		value = shown
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// attachVirtualMachineNetwork fills in the subnet and VPC a VM is attached to. A lookup failure leaves them
// empty instead of failing the detail view, since the runtime detail is still useful on its own.
func attachVirtualMachineNetwork(ctx context.Context, store Store, dns vpcDNS, vm domain.VirtualMachine, detail *domain.VirtualMachineDetail) {
	if vm.SubnetID == "" {
		return
	}
	subnet, err := store.GetSubnet(ctx, vm.ProjectID, vm.SubnetID)
	if err != nil {
		log.Printf("vm %s: read subnet %s: %v", vm.ID, vm.SubnetID, err)
		return
	}
	detail.Subnet = &subnet
	network, err := store.GetNetwork(ctx, vm.ProjectID, subnet.NetworkID)
	if err != nil {
		log.Printf("vm %s: read network %s: %v", vm.ID, subnet.NetworkID, err)
		return
	}
	detail.Network = &network
	detail.InternalName = dns.internalName(ctx, network.ID, vm.ID)
}

func writeError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
