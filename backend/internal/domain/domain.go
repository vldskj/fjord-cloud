package domain

import (
	"errors"
	"net/url"
	"path"
	"strings"
	"time"
)

// StatusUnknown is the status of what the cluster did not tell of.
const StatusUnknown = "Unknown"

type Project struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

type MachineType struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	CPU           int    `json:"cpu"`
	MemoryBytes   int64  `json:"memoryBytes"`
	RootDiskBytes int64  `json:"rootDiskBytes"`
	Enabled       bool   `json:"enabled"`
	// VMCount is the number of VMs using the machine type; only the admin machine type list sets it.
	VMCount *int `json:"vmCount,omitempty"`
}

// MachineTypeInput defines a new machine type.
type MachineTypeInput struct {
	Name          string `json:"name"`
	CPU           int    `json:"cpu"`
	MemoryBytes   int64  `json:"memoryBytes"`
	RootDiskBytes int64  `json:"rootDiskBytes"`
}

// MachineTypeUpdate changes the fields that are set. CPU, memory and disk can only change while no VM uses the
// machine type; the name and whether new VMs may use it can always change.
type MachineTypeUpdate struct {
	Name          *string `json:"name"`
	CPU           *int    `json:"cpu"`
	MemoryBytes   *int64  `json:"memoryBytes"`
	RootDiskBytes *int64  `json:"rootDiskBytes"`
	Enabled       *bool   `json:"enabled"`
}

type Image struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Name      string    `json:"name"`
	OSType    string    `json:"osType"`
	SourceURL string    `json:"sourceUrl"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
	// VirtualSizeBytes is the disk size the image expands to; nil when it could not be read (non-qcow2).
	VirtualSizeBytes *int64 `json:"virtualSizeBytes,omitempty"`
	// MinRootDiskBytes is the smallest machine type root disk that holds the image; nil when the size is unknown.
	MinRootDiskBytes *int64 `json:"minRootDiskBytes,omitempty"`
	// Scope is "public" (registered by an admin, readable by every project; ProjectID is empty) or "project".
	Scope string `json:"scope"`
	// VMCount is the number of VMs using the image across all projects; only the admin image list sets it.
	VMCount *int `json:"vmCount,omitempty"`
	// VMBackups is the number of VM backups that make VMs from the image, which could not once it is deleted: the
	// project list sets it for the project's own images, the admin list for public images.
	VMBackups *int `json:"vmBackups,omitempty"`
	// CacheVolume is the DataVolume holding a copy of the image in the cluster, and CacheStatus its state:
	// "" (no cache: VMs download the URL), Pending, Importing, Ready or Failed. VMs clone a Ready cache.
	CacheVolume string `json:"cacheVolume,omitempty"`
	CacheStatus string `json:"cacheStatus"`
	// StatusMessage explains a Failed status, or why the cache of a Ready image failed (VMs then download it).
	StatusMessage string `json:"statusMessage,omitempty"`
	// StatusReason is a short code for StatusMessage; none when there is none.
	StatusReason string `json:"statusReason,omitempty"`
	// SourceKind says where the image comes from: ImageSourceURL, ImageSourceUpload or ImageSourceSnapshot.
	SourceKind string `json:"sourceKind"`
	// SourceSnapshotID is the root disk snapshot a snapshot image is filled from; SourceName names the
	// uploaded file, or the snapshot and its VM, and stays when they are deleted.
	SourceSnapshotID string `json:"sourceSnapshotId,omitempty"`
	SourceName       string `json:"sourceName,omitempty"`
	// Format is ImageFormatDisk or ImageFormatISO (an installer attached as a CD-ROM).
	Format string `json:"format"`
	// Firmware is what VMs made from the image boot with: FirmwareBIOS or FirmwareEFI.
	Firmware string `json:"firmware"`
	// Progress is the percentage of an image being filled, while the cluster reports one.
	Progress *int `json:"progress,omitempty"`
	// NoCloudInit is set for an image that makes no users and takes no passwords or keys; see IgnoresCloudInit.
	NoCloudInit bool `json:"noCloudInit,omitempty"`
}

// IgnoresCloudInit says whether an image is known to go by none of a VM's cloud-init settings. CirrOS runs user data
// only when it is a script (cirros-dev/cirros@0.6.2:src/sbin/cirros-userdata). It is known by the name of the file it
// was made from, as its makers call it, and never by a name somebody here gave: to take another image for it is worse
// than to miss it. So one made from a VM's disk is not found.
func (i Image) IgnoresCloudInit() bool {
	file := ""
	switch i.SourceKind {
	case ImageSourceURL:
		if source, err := url.Parse(i.SourceURL); err == nil {
			file = path.Base(source.Path)
		}
	case ImageSourceUpload:
		file = i.SourceName
	}
	return strings.HasPrefix(strings.ToLower(file), "cirros-")
}

// Image cache states.
const (
	ImageCachePending   = "Pending"
	ImageCacheImporting = "Importing"
	ImageCacheReady     = "Ready"
	ImageCacheFailed    = "Failed"
)

// CreateImageInput registers a cloud image by URL. CDI downloads it when a VM using the image is created.
type CreateImageInput struct {
	Name             string
	OSType           string
	SourceURL        string
	VirtualSizeBytes *int64
	// Cache asks for the image to be imported into the cluster before use. It applies only when the
	// virtual size is known; the image is then Importing until its cache is Ready.
	Cache bool
	// Format and Firmware default to ImageFormatDisk and FirmwareBIOS.
	Format   string
	Firmware string
}

// CreateUploadImageInput registers an image whose file the browser uploads next. VirtualSizeBytes is read from
// a qcow2 header, or is the file's size.
type CreateUploadImageInput struct {
	Name             string
	OSType           string
	Format           string // ImageFormatDisk (default) or ImageFormatISO
	FileName         string
	VirtualSizeBytes int64
}

// CreateSnapshotImageInput makes a project image from a root disk snapshot.
type CreateSnapshotImageInput struct {
	Name     string
	OSType   string
	Firmware string
	Snapshot Snapshot
}

type Network struct {
	ID         string `json:"id"`
	ProjectID  string `json:"projectId"`
	Name       string `json:"name"`
	CIDR       string `json:"cidr"` // empty for VPCs created before VPC CIDRs existed
	OVNVPCName string `json:"-"`
	Status     string `json:"status"`
	// StatusMessage says why a VPC is not ready, when the cluster says.
	StatusMessage string    `json:"statusMessage,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// States of a subnet in the cluster in which nothing new can go into it.
const (
	SubnetDeleting = "Deleting" // also when deleting it failed halfway; deleting it again finishes that
	SubnetMissing  = "Missing"
)

type Subnet struct {
	ID            string `json:"id"`
	NetworkID     string `json:"networkId"`
	ProjectID     string `json:"projectId"`
	Name          string `json:"name"`
	CIDR          string `json:"cidr"`
	Gateway       string `json:"gateway"`
	Type          string `json:"type"` // private | public
	OVNSubnetName string `json:"-"`
	NADName       string `json:"-"`
	Status        string `json:"status"`
	// StatusMessage says why a subnet is not ready, when the cluster says.
	StatusMessage string    `json:"statusMessage,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// NATGatewayAnchor returns the public subnet that hosts its VPC's shared NAT gateway: the earliest
// created public subnet, ties broken by ID. The anchor cannot be deleted while other public subnets
// remain, so it stays the earliest one for the gateway's whole lifetime.
func NATGatewayAnchor(subnets []Subnet) (Subnet, bool) {
	var anchor Subnet
	found := false
	for _, s := range subnets {
		if s.Type != "public" {
			continue
		}
		if !found || s.CreatedAt.Before(anchor.CreatedAt) || (s.CreatedAt.Equal(anchor.CreatedAt) && s.ID < anchor.ID) {
			anchor = s
			found = true
		}
	}
	return anchor, found
}

// VirtualMachineDeleting is the status of a VM whose deletion was asked for: its row stays, and its project keeps
// counting it, until the cluster has let it go.
const VirtualMachineDeleting = "Deleting"

// ErrVMDisksLeft is wrapped by a VM delete that the cluster took, the VM's own object included, but that could not
// delete all of its disks yet: the delete is under way, and doing it again deletes the rest.
var ErrVMDisksLeft = errors.New("the virtual machine was deleted but some of its disks were not")

type VirtualMachine struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	ImageID   string `json:"imageId"`
	// MachineTypeID is the machine type the VM was created from; empty when the user entered its size.
	MachineTypeID string    `json:"machineTypeId,omitempty"`
	SubnetID      string    `json:"subnetId"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	// The VM's size, saved at creation so it stays right after its machine type is resized or deleted.
	CPU           int   `json:"cpu"`
	MemoryBytes   int64 `json:"memoryBytes"`
	RootDiskBytes int64 `json:"rootDiskBytes"`
	// PrivateIP is filled in by the VM list only, for VMs that run.
	PrivateIP string `json:"privateIp,omitempty"`
	// RootDiskGeneration is the root disk in use: 0 is the disk the VM was created with, and each revert to a
	// snapshot moves the VM onto a new one.
	RootDiskGeneration int `json:"-"`
	// RevertDisk is the newest root disk number any revert used; every attempt gets a new one.
	RevertDisk int `json:"-"`
	// RevertingTo is the snapshot the root disk is being reverted to; RevertError is why the last revert failed.
	RevertingTo string `json:"revertingTo,omitempty"`
	RevertError string `json:"revertError,omitempty"`
	// RevertReason is a short code for RevertError; none when there is none.
	RevertReason string `json:"revertReason,omitempty"`
	// OSType and Firmware are what the VM runs and boots with: copied from its image, or chosen for an ISO install.
	OSType   string `json:"osType"`
	Firmware string `json:"firmware"`
	// For a VM installed from an ISO (ImageID is the install ISO): whether the install ISO is still in its
	// CD-ROM, and the driver ISO in the second CD-ROM, if any.
	InstallISOAttached bool   `json:"installIsoAttached"`
	DriverISOImageID   string `json:"driverIsoImageId,omitempty"`
	// MediaImageID is the ISO in the VM's own CD-ROM drive, which any VM can have an ISO put in and taken out of;
	// empty when the drive is empty. MediaGeneration numbers the copy of it the drive holds, and MediaNewest the newest
	// copy ever made: every insert makes the next one, so a copy being deleted never shares a name with a new one.
	MediaImageID    string `json:"mediaImageId,omitempty"`
	MediaGeneration int    `json:"-"`
	MediaNewest     int    `json:"-"`
	// MediaCleared is the newest number up to which no copy is left in the cluster. It stays below the copy in the
	// drive, which is looked for again once it is taken out: see MediaClearable.
	// MediaLeft numbers disks that were in the way of a copy: they are not the VM's, and never deleted with it.
	MediaCleared int   `json:"-"`
	MediaLeft    []int `json:"-"`
	// The key pair the VM was created with, as it was then; empty without one.
	KeyPairName        string `json:"keyPairName,omitempty"`
	KeyPairFingerprint string `json:"keyPairFingerprint,omitempty"`
	// SourceBackupID is the backup a VM was made from. Until the line has filled its disks from it, RestoreState says
	// where that is (the values of a volume's), and RestoreError why it failed or is held; both are empty after.
	SourceBackupID string `json:"sourceBackupId,omitempty"`
	RestoreState   string `json:"restoreState,omitempty"`
	RestoreError   string `json:"restoreError,omitempty"`
	// RestoreReason is a short code for RestoreError; none when unknown.
	RestoreReason string `json:"restoreReason,omitempty"`
	// GuestHostname is, for a VM made from a backup, the name its guest had; empty for any other, whose guest is
	// named after its ID.
	GuestHostname string `json:"-"`
}

// RestoreVMInput is what a VM made from a backup takes of its own: its name and network. The rest is the backup's.
type RestoreVMInput struct {
	Name             string
	SubnetID         string
	PrivateIP        string
	SecurityGroupIDs []string
}

type CreateVirtualMachineInput struct {
	Name          string
	ImageID       string
	MachineTypeID string
	// Custom is the size the user entered instead of a machine type; set exactly one of the two.
	Custom   *MachineSize
	SubnetID string
	// PrivateIP is the address in the subnet the VM is to have; empty leaves it to the network.
	PrivateIP string
	// SecurityGroupIDs are groups in the subnet's VPC; empty attaches the VPC's default group.
	SecurityGroupIDs []string
	CloudInit        *CloudInitConfig
	// RequestedBy is the user whose key pairs CloudInit may name.
	RequestedBy string
	// Boot installs from an ISO onto a blank root disk, in place of ImageID; CloudInit is not used then.
	Boot *BootFromISO
}

// BootFromISO is an ISO install: the install ISO, an optional driver ISO (Windows' virtio drivers) and the OS.
type BootFromISO struct {
	ISO       string
	DriverISO string
	OSType    string
}

// MachineSize is a VM size entered by the user (직접 입력) instead of picked from the machine types.
type MachineSize struct {
	CPU           int   `json:"cpu"`
	MemoryBytes   int64 `json:"memoryBytes"`
	RootDiskBytes int64 `json:"rootDiskBytes"`
}

// CustomMachineTypeSettings says whether users may enter a VM size themselves and up to which size.
type CustomMachineTypeSettings struct {
	Enabled          bool  `json:"enabled"`
	MaxCPU           int   `json:"maxCpu"`
	MaxMemoryBytes   int64 `json:"maxMemoryBytes"`
	MaxRootDiskBytes int64 `json:"maxRootDiskBytes"`
}

// DefaultUsername is the user made in a VM for a password or key that comes without a user name.
const DefaultUsername = "cloudia"

type CloudInitConfig struct {
	Username string `json:"username"`
	Password string `json:"password"`
	// SSHPublicKey may hold several, one per line. See ParseSSHPublicKeys.
	SSHPublicKey string `json:"sshPublicKey"`
	// KeyPairID is a key pair of who asks, in place of SSHPublicKey.
	KeyPairID string `json:"keyPairId"`
}

type VirtualMachineProvisioningPlan struct {
	VirtualMachine VirtualMachine
	Image          Image
	Subnet         *Subnet
	// PrivateIP is the address the user chose; empty leaves it to the network.
	PrivateIP string
	// VPCDNS is set when the VPC has a DNS server for the VM to ask.
	VPCDNS         bool
	SecurityGroups []SecurityGroupRef
	// NetworkGuard is set when every port also gets the groups that close the cluster's ranges.
	NetworkGuard bool
	CloudInit    *CloudInitConfig
	// Volumes are attached from the start.
	Volumes []Volume
	// MountVolumes has the first boot format the blank ones among Volumes and mount them, through cloud-init.
	MountVolumes bool
	// InstallISO and DriverISO are set for an ISO install: the root disk is blank and they go in CD-ROMs.
	InstallISO *Image
	DriverISO  *Image
	// FromBackup is set for a VM made from a backup: its disks are blank, to be filled by the backup line, and it
	// stays stopped meanwhile.
	FromBackup bool
}

// MediaDrive is a VM's own CD-ROM drive: whether the VM has it, the ISO in it, and how putting it in or taking it out
// is going (Empty, Inserting, Inserted, Ejecting or Failed, with why).
type MediaDrive struct {
	Drive   bool   `json:"drive"`
	ImageID string `json:"imageId,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

// Kinds of a VM's disks. The two ISOs are those that a VM was installed from; Media is what is in its own drive.
const (
	DiskRoot       = "root"
	DiskVolume     = "volume"
	DiskInstallISO = "installIso"
	DiskDriverISO  = "driverIso"
	DiskMedia      = "media"
)

// FailedDisk is a disk that could not be made, which keeps its VM from starting.
type FailedDisk struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"` // of a volume
	Disk string `json:"-"`              // what the cluster calls it in the VM
}

type VirtualMachineDetail struct {
	VirtualMachine   VirtualMachine `json:"virtualMachine"`
	RuntimeStatus    string         `json:"runtimeStatus"`
	FailureReason    string         `json:"failureReason"`
	FailureMessage   string         `json:"failureMessage"`
	VMIPhase         string         `json:"vmiPhase"`
	VMIIP            string         `json:"vmiIp"`
	NodeName         string         `json:"nodeName"`
	DataVolumePhase  string         `json:"dataVolumePhase"`
	DataVolumeStatus string         `json:"dataVolumeStatus"`
	PVCPhase         string         `json:"pvcPhase"`
	PVCCapacity      string         `json:"pvcCapacity"`
	// RootDiskGrowing says the cluster has not given the root disk the VM's root disk size yet; RootDiskGrowMessage
	// is what it says against it. How large the disk the guest sees has become cannot be read.
	RootDiskGrowing     bool           `json:"rootDiskGrowing,omitempty"`
	RootDiskGrowMessage string         `json:"rootDiskGrowMessage,omitempty"`
	ConsoleAvailable    bool           `json:"consoleAvailable"`
	Events              []RuntimeEvent `json:"events"`
	// Subnet and Network describe where the VM is attached; both are nil for a VM on the pod network.
	Subnet  *Subnet  `json:"subnet,omitempty"`
	Network *Network `json:"network,omitempty"`
	// InternalName is the VM's name inside its VPC; empty when the VPC has no DNS server yet.
	InternalName string `json:"internalName,omitempty"`
	// SecurityGroups is empty for a VM on the pod network and for one created before security groups existed.
	SecurityGroups []SecurityGroupRef `json:"securityGroups"`
	FloatingIP     *FloatingIPRef     `json:"floatingIp,omitempty"`
	// Media is the VM's own CD-ROM drive; nil when its state could not be read.
	Media *MediaDrive `json:"media,omitempty"`
	// PauseReason says why a Paused VM is paused: IOError when KubeVirt paused it on a disk error, User when someone
	// paused it in the cluster, Other otherwise. Empty unless the VM is Paused.
	PauseReason string `json:"pauseReason,omitempty"`
	// StateUnread says that the cluster did not answer in time, so what only it knows is left out.
	StateUnread bool `json:"stateUnread,omitempty"`
	// Moving says that an admin moves the VM to another host by turning it off and on.
	Moving bool `json:"moving,omitempty"`
	// MovingRunning says that an admin moves the VM to another host while it runs. At most one of the two is true.
	MovingRunning bool `json:"movingRunning,omitempty"`
	// Restarting says that a restart was asked for and the VM's new instance is not there yet.
	Restarting bool `json:"restarting,omitempty"`
	// FailedDisk is why the VM does not start; nil unless it has Failed for one.
	FailedDisk *FailedDisk `json:"failedDisk,omitempty"`
}

type RuntimeEvent struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type PreflightCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type PreflightResult struct {
	Status string           `json:"status"`
	Checks []PreflightCheck `json:"checks"`
}

// VPCRanges is a VPC and the ranges its addresses are in.
type VPCRanges struct {
	ID    string
	CIDRs []string
}

// SubnetInside is a subnet and the ranges of all subnets of its VPC.
type SubnetInside struct {
	OVNSubnetName string
	CIDRs         []string
}

// MediaClearable is what MediaCleared may become when a read of the cluster finds no old copy of the VM's drive: the
// number below the copy in the drive, as that copy is still there and is to be found and deleted once it is taken
// out; the newest when the drive is empty.
func (vm VirtualMachine) MediaClearable() int {
	if vm.MediaImageID != "" {
		return min(vm.MediaGeneration-1, vm.MediaNewest)
	}
	return vm.MediaNewest
}

// MediaToClear says whether the VM's drive may have old copies to clear: not all of them are known gone, or an insert
// beside the ISO in the drive failed, whose copy is numbered past it, where the cleared mark does not reach.
func (vm VirtualMachine) MediaToClear() bool {
	return vm.MediaCleared < vm.MediaClearable() || vm.MediaImageID != "" && vm.MediaNewest > vm.MediaGeneration
}
