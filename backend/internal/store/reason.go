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
