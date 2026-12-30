package domain

import "strings"

import "time"

// What a backup is of.
const (
	BackupKindVolume = "volume"
	// BackupKindVM is a backup of a stopped VM: its root disk and every volume attached to it, in one copy.
	BackupKindVM = "vm"
)

// What a disk of a VM's backup was.
const (
	BackupPartRootDisk = "rootdisk"
	BackupPartVolume   = "volume"
)

// BackupPart is one disk of a VM's backup as it was when the backup was asked for, in the order the backup holds them:
// the root disk first, then the attached volumes.
type BackupPart struct {
	Kind string `json:"kind"`
	// VolumeID is the volume's, for a volume; Name is the volume's name, or the VM's for its root disk.
	VolumeID       string `json:"volumeId,omitempty"`
	Name           string `json:"name"`
	SizeBytes      int64  `json:"sizeBytes"`
	DiskGeneration int    `json:"diskGeneration"`
}

// BackupVM is what a VM's backup keeps of the VM itself, to make a VM like it again.
type BackupVM struct {
	ImageID       string `json:"imageId,omitempty"`
	MachineTypeID string `json:"machineTypeId,omitempty"`
	CPU           int    `json:"cpu"`
	MemoryBytes   int64  `json:"memoryBytes"`
	RootDiskBytes int64  `json:"rootDiskBytes"`
	SubnetID      string `json:"subnetId,omitempty"`
	OSType        string `json:"osType,omitempty"`
	Firmware      string `json:"firmware,omitempty"`
	// Hostname is the name the VM's guest had, which a VM made from the backup keeps.
	Hostname string `json:"hostname,omitempty"`
}

// The states of a backup, in the order a backup goes through them. A backup that is Queued waits its turn in the one
// line of disk copies; Running is being copied to the backup store; Ready can make volumes. Cancelling and Deleting wait
// for the copy to stop and for its files to be gone from the store; then the row goes.
const (
	BackupQueued     = "Queued"
	BackupRunning    = "Running"
	BackupReady      = "Ready"
	BackupFailed     = "Failed"
	BackupCancelling = "Cancelling"
	BackupDeleting   = "Deleting"
)

// What the last check of the backup store said of a backup's files.
const (
	BackupInStore  = "present"
	BackupNotStore = "missing"
)

// Backup is a copy of a disk kept in the backup store, apart from the disks. It outlives what it was taken of, and
// makes new volumes only.
type Backup struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	// SourceID and SourceName name the volume the backup was taken of; SourceID stays when the volume goes.
	SourceID   string `json:"sourceId"`
	SourceName string `json:"sourceName"`
	// SourceDiskGeneration is the disk of the volume the backup is taken of.
	SourceDiskGeneration int `json:"-"`
	// SizeBytes is the volume's size, which a volume made from the backup also gets; for a VM, all its disks'.
	SizeBytes int64 `json:"sizeBytes"`
	// Parts are the disks of a VM's backup, and VM what it keeps of the VM; none for a volume's.
	Parts []BackupPart `json:"parts,omitempty"`
	VM    *BackupVM    `json:"vm,omitempty"`
	// StoredBytes is the space the backup takes in the store, compressed, once it is ready.
	StoredBytes int64 `json:"storedBytes,omitempty"`
	// Disks are the files of the backup, with their checksums, once it is ready.
	Disks         []BackupDisk `json:"-"`
	Status        string       `json:"status"`
	StatusMessage string       `json:"statusMessage,omitempty"`
	// StatusReason is a short code for StatusMessage, for the screens to say in words of their own; none when unknown.
	StatusReason string `json:"statusReason,omitempty"`
	// ProgressBytes is how much of the disk has been read, and ProgressAt when it last grew.
	ProgressBytes int64      `json:"progressBytes,omitempty"`
	ProgressAt    *time.Time `json:"-"`
	// StoreState is what the last check of the store said of the backup's files, and StoreCheckedAt when.
	StoreState     string     `json:"storeState,omitempty"`
	StoreCheckedAt *time.Time `json:"storeCheckedAt,omitempty"`
	CreatedBy      string     `json:"createdBy,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

// BackupDisk is one disk of a backup in the store: the file, its size, and the SHA-256 of the disk as read and of the
// file as written.
type BackupDisk struct {
	File       string `json:"file"`
	SizeBytes  int64  `json:"sizeBytes"`
	DiskSHA256 string `json:"diskSha256"`
	FileBytes  int64  `json:"fileBytes"`
	FileSHA256 string `json:"fileSha256"`
}

// The states of a volume being made from a backup. Empty is a volume that is not, or no longer.
const (
	RestoreQueued     = "Queued"
	RestoreRunning    = "Running"
	RestoreFailed     = "Failed"
	RestoreCancelling = "Cancelling"
	// RestoreHeld is a volume that may hold data it was not filled with: the mover found its disk not blank, or its
	// fill vanished, or its disk was found attached. It is kept, not attachable, until its owner keeps it as it is
	// (AcceptRestore) or deletes it.
	RestoreHeld = "Held"
)

// BackupWork is the next thing the line of disk copies has to do: a backup to copy, a volume to fill from a backup,
// or a backup whose files are to go.
type BackupWork struct {
	// Kind is "restore", "delete" or "backup".
	Kind   string
	Backup Backup
	// Volume is the volume a restore fills.
	Volume Volume
	// VM and Volumes are the VM a VM's restore makes, and its volumes in the backup's order.
	VM      VirtualMachine
	Volumes []Volume
	// Age is how long ago the volume of a restore was asked for, by the database's clock.
	Age time.Duration
}

// BackupStoreState is the one row of what is known of the backup store.
type BackupStoreState struct {
	// StoreID is the mark kept in the store, so that a store that is another one is not taken for this one.
	StoreID string
	// LastProject is the project whose work went last, so that the next one goes to another project first.
	LastProject string
	CheckedAt   *time.Time
	// CheckAge is how long ago the last check was, by the database's clock.
	CheckAge   time.Duration
	CheckError string
	FreeBytes  int64
	TotalBytes int64
	// ReadAt is when a check last read this store, and ReadAge how long ago, by the database's clock; nil when none has.
	ReadAt  *time.Time
	ReadAge time.Duration
}

// GuestName is the name a VM's guest has: the one it kept from a backup, or what KubeVirt makes of the VM's ID, the
// part before a dot, at most 63 characters.
func (vm VirtualMachine) GuestName() string {
	if vm.GuestHostname != "" {
		return vm.GuestHostname
	}
	return VMGuestName(vm.ID)
}

// VMGuestName is the name KubeVirt gives the guest of the VM of an ID that sets none.
func VMGuestName(id string) string {
	name, _, _ := strings.Cut(id, ".")
	return name[:min(len(name), 63)]
}
