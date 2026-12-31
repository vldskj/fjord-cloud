package store

import (
	"cmp"
	"regexp"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/mover"
)

// A failure's code is read from its message, which the backup line and the mover write in words of their own; the
// screens show a short phrase by the code, and the message itself to admins. A message that is none of theirs has no
// code but UNKNOWN. httpapi's backup line tests see that each message they make has the code meant.

// reasonRule gives a code to a message that holds one of the words, the first rule that matches.
type reasonRule struct {
	code  string
	words []string
}

// Read first: what the mover found, which a held restore's message adds its own words to.
var moverReasons = []reasonRule{
	{"STORE_FULL", []string{mover.ErrNoRoom.Error()}},
	// An older mover told a failed read and a volume read back wrong as ErrChecksum, with these words after it.
	{"STORE_UNREADABLE", []string{mover.ErrChecksum.Error() + ": read /"}},
	{"READ_BACK_DIFFERS", []string{"read back is not the backup's disk"}},
	{"CHECKSUM", []string{mover.ErrChecksum.Error()}},
	{"STORE_OTHER", []string{mover.ErrOtherStore.Error(), StoreNotThisOne}},
	{"STORE_UNREADABLE", []string{mover.ErrStoreRead.Error()}},
	{"STORE_SPACE_UNREADABLE", []string{mover.ErrSpaceUnreadable.Error()}},
	{"READ_BACK_DIFFERS", []string{mover.ErrReadBack.Error()}},
	{"DISK_HAS_DATA", []string{mover.ErrTargetHasData.Error()}},
	{"DISK_TOO_SMALL", []string{mover.ErrTargetSize.Error()}},
}

var backupReasons = []reasonRule{
	{"VM_RUNNING", []string{domain.FailVMRunningInBackup}},
	{"VM_NOT_STOPPED", []string{domain.FailVMNotStopped}},
	{"VM_STATE_UNREADABLE", []string{domain.FailVMStateUnreadable}},
	{"JOB_NOT_MADE", []string{domain.FailJobNotMade}},
	{"JOB_UNREADABLE", []string{domain.FailJobUnreadable}},
	{"JOB_GONE", []string{domain.FailJobGone}},
	{"POD_NOT_STARTED", []string{domain.FailPodNotStarted}},
	{"STALLED", []string{domain.FailNoProgress}},
	{"RESULT_UNREADABLE", []string{domain.FailResultUnreadable, domain.FailCopiedSome}},
	{"DISK_NOT_AVAILABLE", []string{domain.FailVolumeDisk}},
	{"MOVER_FAILED", []string{domain.FailMover, domain.FailMoverJob, domain.FailMoverPod}},
}

var restoreReasons = []reasonRule{
	{"CANCELLED_HELD", []string{domain.FailCancelledStateUnreadable, domain.FailCancelledBeforeStart, domain.FailCancelledCopyUnreadable,
		domain.FailCancelledBeforeBlank}},
	{"VM_RUNNING", []string{domain.FailVMRunningInRestore, domain.FailVMRunningBeforeFill}},
	{"DISK_ATTACHED", []string{domain.FailDiskAttached}},
	{"VM_NOT_MADE", []string{domain.FailVMNotMade}},
	{"VM_STATE_UNREADABLE", []string{domain.FailVMStateUnreadable}},
	{"JOB_NOT_MADE", []string{domain.FailCopyNotStarted}},
	{"JOB_UNREADABLE", []string{domain.FailCopyUnreadable}},
	{"JOB_GONE", []string{domain.FailCopyGone}},
	{"POD_NOT_STARTED", []string{domain.FailPodNotStarted}},
	{"STALLED", []string{domain.FailCopyStalled, domain.FailNoProgress}},
	{"DISK_NOT_READY", []string{domain.FailVolumeDisk, domain.FailBlankDiskNotMade}},
	{"MOVER_FAILED", []string{domain.FailMover, domain.FailMoverJob, domain.FailMoverPod}},
}

// queuedDisk is a VM's disk that was not ready to be filled, as domain.FailDiskNotReady says it: "its root disk
// (disk 0) is Missing".
var queuedDisk = func() *regexp.Regexp {
	parts := strings.Split(domain.FailDiskNotReady("\x00", "\x00"), "\x00") // around the disk and its status
	return regexp.MustCompile("^" + regexp.QuoteMeta(parts[0]) + ".+" + regexp.QuoteMeta(parts[1]) + `\S` + regexp.QuoteMeta(parts[2]))
}()

func reasonOf(message string, rules ...[]reasonRule) string {
	for _, list := range rules {
		for _, r := range list {
			for _, w := range r.words {
				if strings.Contains(message, w) {
					return r.code
				}
			}
		}
	}
	return ""
}

// unknownReason is the code of a failure whose message is none of the line's or the mover's words.
const unknownReason = "UNKNOWN"

// BackupReason is the code of why a backup failed, or why its delete did, read from its message; "" when there is
// none.
func BackupReason(message string) string {
	if message == "" {
		return ""
	}
	return cmp.Or(reasonOf(message, moverReasons, backupReasons), unknownReason)
}

// RestoreReason is the code of why a volume's or a VM's restore failed or is held, read from its message; "" when
// there is none.
func RestoreReason(message string) string {
	switch {
	case message == "":
		return ""
	case message == RestoreCancelled:
		return "CANCELLED"
	}
	if code := reasonOf(message, moverReasons, restoreReasons); code != "" {
		return code
	}
	if queuedDisk.MatchString(message) {
		return "DISK_NOT_READY"
	}
	return unknownReason
}

// An image's: this console's own words first, then CDI v1.67.0's importer and controller. Larger than the disk is read
// before a broken format, since CDI says both while it converts, and a broken format before a broken download, since a
// compressed file it cannot open is told while it is still being read.
var imageReasons = []reasonRule{
	{"IMAGE_UPLOAD_BROKEN", []string{domain.FailImageUploadBroken}},
	{"IMAGE_UPLOAD_MISMATCH", []string{domain.FailImageUploadMismatch}},
	{"IMAGE_DATA_LOST", []string{domain.FailImageDataLost}},
	{"SOURCE_SNAPSHOT_GONE", []string{domain.FailImageSnapshotGone}},
	{"SOURCE_SNAPSHOT_FAILED", []string{domain.FailImageSnapshotFailed}},
	{"IMAGE_CACHE_NOT_MADE", []string{domain.FailImageCacheNotCreated}},
	{"IMAGE_FORMAT", []string{domain.FailImageFormatRefused}},
	{"IMAGE_IMPORT_FAILED", []string{domain.FailImageImport}},
	{"IMAGE_TOO_LARGE", []string{"DataVolume too small to contain image", "is larger than the reported available storage",
		"A larger PVC is required", "no space left on device", "disk quota exceeded"}},
	{"IMAGE_FORMAT", []string{"Invalid format ", "invalid because it has invalid backing file", "could not create gzip reader",
		"could not create zst reader", "could not create xz reader", "unable to determine original qcow2 file size",
		"Conversion to Raw failed", "Unable to convert source data to target format"}},
	{"IMAGE_URL_UNREACHABLE", []string{"HTTP request errored"}},
	{"IMAGE_DOWNLOAD_BROKEN", []string{"Unable to transfer source data to "}},
}

// uploadServerRefused begins the words of CDI's upload server for a file it could not make a disk of, as
// kubevirt.FileRefusedError carries them.
const uploadServerRefused = "Saving stream failed: "

// httpAnswer is the answer of an image's address that was not 200, as CDI says it.
var httpAnswer = regexp.MustCompile(`expected status code \d+, got (\d{3})`)

// anAddress is an address in an image's words, quoted as Go's HTTP client quotes it or not: it is the user's, and
// words in it are not read.
var anAddress = regexp.MustCompile(`"[^"]*://[^"]*"|\S+://\S+`)

// snapshotReasons are the words of csi-snapshotter and snapshot-controller v8.4.0, and of csi-driver-nfs v4.13.3
// inside them. A failed copy is read before a failed mount: the driver's copy holds the server's own words.
var snapshotReasons = []reasonRule{
	// The CSI codes csi-snapshotter does not take for a final failure: the snapshot may still be being taken, and is
	// tried again (pkg/sidecar-controller/snapshot_controller.go isCSIFinalError).
	{"SNAPSHOT_SLOW", []string{"code = DeadlineExceeded"}},
	{"SNAPSHOT_RETRYING", []string{"code = Unavailable", "code = ResourceExhausted", "code = Aborted", "code = Canceled"}},
	{"SNAPSHOT_COPY_FAILED", []string{"failed to create archive for snapshot", "failed to make subdirectory"}},
	{"SNAPSHOT_STORAGE_UNREACHABLE", []string{"failed to mount snapshot nfs server", "failed to mount src nfs server"}},
	{"SNAPSHOT_SOURCE_MISSING", []string{"PVC source for snapshot", "failed to create source volume", "failed to create nfsSnapshot"}},
	{"SNAPSHOT_RECORD_LOST", []string{"VolumeSnapshotContent is missing", "is not bound to the VolumeSnapshot correctly",
		"Snapshot failed to bind VolumeSnapshotContent", "is bound to a different snapshot", "while expecting a",
		"Failed to create snapshot content"}},
}

// revertReasons: CDI v1.67.0 fails a disk made from a snapshot only when its claim is lost.
var revertReasons = []reasonRule{
	{"REVERT_DISK_LOST", []string{"Claim Lost"}},
	{"REVERT_NOT_MADE", []string{domain.FailRevertDiskNotMade}},
}

// ImageReason is the code of why an image failed, or why the cache of an image still in use did, read from its
// statusMessage; "" when there is none.
func ImageReason(message string) string {
	if message == "" {
		return ""
	}
	message = anAddress.ReplaceAllString(message, `""`)
	if code := reasonOf(message, imageReasons); code != "" {
		// An upload that broke off after the upload server got the file whole is none the user can tell.
		if code == "IMAGE_DOWNLOAD_BROKEN" && strings.Contains(message, uploadServerRefused) {
			return unknownReason
		}
		return code
	}
	if m := httpAnswer.FindStringSubmatch(message); m != nil {
		switch {
		case m[1] == "404" || m[1] == "410":
			return "IMAGE_URL_NOT_FOUND"
		case m[1][0] == '4':
			return "IMAGE_URL_REFUSED"
		}
		return "IMAGE_URL_UNREACHABLE"
	}
	return unknownReason
}

// SnapshotReason is the code of why a snapshot failed, read from its statusMessage; "" when there is none.
func SnapshotReason(message string) string {
	if message == "" {
		return ""
	}
	return cmp.Or(reasonOf(message, snapshotReasons), unknownReason)
}

// RevertReason is the code of why a volume's or a VM's last revert failed, read from its revertError; "" when there
// is none.
func RevertReason(message string) string {
	if message == "" {
		return ""
	}
	return cmp.Or(reasonOf(message, revertReasons), unknownReason)
}
