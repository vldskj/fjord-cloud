package store

import (
	"regexp"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/mover"
)

// A failure's code is read from its message, which the backup line and the mover write in words of their own; the
// screens show a short phrase by the code, and the message itself to admins. A message that is none of theirs has no
// code. httpapi's backup line tests see that each message they make has the code meant.

// reasonRule gives a code to a message that holds one of the words, the first rule that matches.
type reasonRule struct {
	code  string
	words []string
}

// Read first: what the mover found, which a held restore's message adds its own words to.
var moverReasons = []reasonRule{
	{"STORE_FULL", []string{mover.ErrNoRoom.Error()}},
	{"CHECKSUM", []string{mover.ErrChecksum.Error()}},
	{"STORE_OTHER", []string{mover.ErrOtherStore.Error(), StoreNotThisOne}},
	{"DISK_HAS_DATA", []string{mover.ErrTargetHasData.Error()}},
	{"DISK_TOO_SMALL", []string{mover.ErrTargetSize.Error()}},
}

var backupReasons = []reasonRule{
	{"VM_RUNNING", []string{"the virtual machine was found running while it was backed up"}},
	{"VM_NOT_STOPPED", []string{"the virtual machine was not stopped for"}},
	{"VM_STATE_UNREADABLE", []string{"whether the virtual machine is stopped could not be read"}},
	{"JOB_NOT_MADE", []string{"the mover's Job could not be made"}},
	{"JOB_UNREADABLE", []string{"the mover's Job could not be read"}},
	{"JOB_GONE", []string{"the mover's Job went away"}},
	{"POD_NOT_STARTED", []string{"its pod did not start"}},
	{"STALLED", []string{"no progress for"}},
	{"RESULT_UNREADABLE", []string{"the mover's result could not be read", "the mover copied "}},
	{"DISK_NOT_AVAILABLE", []string{"the volume's disk is "}},
	{"MOVER_FAILED", []string{"the mover failed"}},
}

var restoreReasons = []reasonRule{
	{"CANCELLED_HELD", []string{"it was cancelled "}},
	{"VM_RUNNING", []string{"was found running while its disks were filled", "it was found running before its disks were filled"}},
	{"DISK_ATTACHED", []string{"its disk was found attached before it was filled"}},
	{"VM_STATE_UNREADABLE", []string{"whether the virtual machine is stopped could not be read"}},
	{"JOB_NOT_MADE", []string{"its copy could not be started"}},
	{"JOB_UNREADABLE", []string{"its copy could not be read"}},
	{"JOB_GONE", []string{"its copy went away"}},
	{"POD_NOT_STARTED", []string{"its pod did not start"}},
	{"STALLED", []string{"made no progress for", "no progress for"}},
	{"MOVER_FAILED", []string{"the mover failed"}},
}

// queuedDisk is a VM's or volume's disk that was not ready to be filled: "the volume's disk is Failed", "its root
// disk (disk 0) is Missing".
var queuedDisk = regexp.MustCompile(`^(the volume's disk|its (root disk|volume .*|disk \d+) \(disk \d+\)|its disk \d+) is `)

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

// BackupReason is the code of why a backup failed, or why its delete did, read from its message; "" when it has none.
func BackupReason(message string) string {
	if message == "" {
		return ""
	}
	return reasonOf(message, moverReasons, backupReasons)
}

// RestoreReason is the code of why a volume's or a VM's restore failed or is held, read from its message; "" when it
// has none.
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
	return ""
}
