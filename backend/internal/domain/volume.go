package domain

import (
	"errors"
	"time"
)

const (
	// VolumeMinGiB and VolumeMaxGiB bound a volume's size.
	VolumeMinGiB = 1
	VolumeMaxGiB = 1024
	// MaxVolumesPerVM is how many volumes one virtual machine can have attached.
	MaxVolumesPerVM = 8
)

// Volume is an extra disk a project creates on its own and attaches to one virtual machine at a time. It
// outlives the virtual machine: deleting the machine detaches it.
type Volume struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	// VMID is the attached virtual machine, empty when detached.
	VMID string `json:"vmId,omitempty"`
	// VMMoving says that an admin moves that virtual machine to another host, which keeps the volume as it is. Only a volume
	// asked for by itself tells it. It is left out when it could not be read: what the move is in the way of is refused then.
	VMMoving bool `json:"vmMoving,omitempty"`
	// Status and StatusMessage come from the cluster; the store leaves them empty.
	Status        string `json:"status,omitempty"`
	StatusMessage string `json:"statusMessage,omitempty"`
	// Growing says the cluster has not given the volume's disk its size yet; GrowMessage is what it says against it.
	// SizeBytes is what the volume was asked to have. How large the disk the guest sees has become cannot be read.
	Growing     bool   `json:"growing,omitempty"`
	GrowMessage string `json:"growMessage,omitempty"`
	// GrowthUnread says whether the disk grows could not be read: Growing false is then not known.
	GrowthUnread bool `json:"-"`
	// StateUnread says the cluster did not answer in time: Status is what the database alone implies.
	StateUnread bool `json:"stateUnread,omitempty"`
	// DevicePath is where an attached volume shows up inside the guest.
	DevicePath string `json:"devicePath,omitempty"`
	// SourceSnapshotID is the snapshot the volume was made from, if any.
	SourceSnapshotID string `json:"sourceSnapshotId,omitempty"`
	// DiskGeneration counts the disks a volume has had: each revert to a snapshot moves it to a new one.
	DiskGeneration int `json:"-"`
	// RevertDisk is the generation of the newest disk a revert made; while reverting, the one being made.
	// Each revert takes a new one, so a cancelled revert's disk, still going away, is never reused.
	RevertDisk int `json:"-"`
	// RevertingTo is the snapshot the volume is being reverted to, empty otherwise.
	RevertingTo string `json:"revertingTo,omitempty"`
	// RevertError is why the last revert failed; a new revert clears it.
	RevertError string `json:"revertError,omitempty"`
	// RevertReason is a short code for RevertError; none when there is none.
	RevertReason string `json:"revertReason,omitempty"`
	// SourceBackupID is the backup the volume was made from, if any.
	SourceBackupID string `json:"sourceBackupId,omitempty"`
	// RestoreState is where filling the volume from its backup is (domain.Restore*), empty once it is done. The
	// volume cannot be attached before.
	RestoreState string `json:"restoreState,omitempty"`
	// RestoreError is why filling it from its backup failed.
	RestoreError string `json:"restoreError,omitempty"`
	// RestoreReason is a short code for RestoreError; none when unknown.
	RestoreReason string    `json:"restoreReason,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

type CreateVolumeInput struct {
	Name    string `json:"name"`
	SizeGiB int    `json:"sizeGiB"`
	// SnapshotID makes the volume from a snapshot; its size is then the snapshot's.
	SnapshotID string `json:"snapshotId,omitempty"`
}

// ErrDiskInTheWay is in the error of making a revert's new disk when one of its name is in the cluster already,
// made by something else, as after a database restored from a backup older than the disk.
var ErrDiskInTheWay = errors.New("is in the cluster already, made by something else")
