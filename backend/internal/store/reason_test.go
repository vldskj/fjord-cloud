package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/mover"
)

// A failure's code is read from its message, as the line and the mover write it; one that is none of theirs is UNKNOWN.
func TestBackupReason(t *testing.T) {
	for message, want := range map[string]string{
		mover.ErrNoRoom.Error(): "STORE_FULL",
		fmt.Errorf("%w: the disk's SHA-256 differs", mover.ErrChecksum).Error(): "CHECKSUM",
		mover.ErrOtherStore.Error(): "STORE_OTHER",
		StoreNotThisOne:             "STORE_OTHER",
		"the virtual machine was found running while it was backed up":       "VM_RUNNING",
		"the virtual machine was not stopped for 10m0s":                      "VM_NOT_STOPPED",
		"whether the virtual machine is stopped could not be read for 10m0s": "VM_STATE_UNREADABLE",
		"the mover's Job could not be made for 10m0s":                        "JOB_NOT_MADE",
		"the mover's Job could not be read for 10m0s":                        "JOB_UNREADABLE",
		"the mover's Job went away before it ended":                          "JOB_GONE",
		"no progress for 10m0s":                                              "STALLED",
		"no progress for 10m0s; its pod did not start (Unschedulable)":       "POD_NOT_STARTED",
		"the mover's result could not be read":                               "RESULT_UNREADABLE",
		"the mover copied 1 disks of 2":                                      "RESULT_UNREADABLE",
		"the volume's disk is Missing":                                       "DISK_NOT_AVAILABLE",
		"the mover failed":                                                   "MOVER_FAILED",
		domain.FailMoverJob:                                                  "MOVER_FAILED",
		domain.FailMoverJob + " (DeadlineExceeded)":                          "MOVER_FAILED",
		domain.FailMoverPod:                                                  "MOVER_FAILED",
		fmt.Errorf("%w: %w", mover.ErrStoreRead, errors.New("read x: stale NFS file handle")).Error():              "STORE_UNREADABLE",
		fmt.Errorf("%w: %w", mover.ErrSpaceUnreadable, errors.New("statfs /store: stale NFS file handle")).Error(): "STORE_SPACE_UNREADABLE",
		"":                                 "",
		"open /store/x: permission denied": "UNKNOWN",
		"read 10 bytes of a 20 byte disk":  "UNKNOWN",
	} {
		if got := BackupReason(message); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
}

func TestRestoreReason(t *testing.T) {
	held := "; it may hold data it was not made from, or be partly filled"
	for message, want := range map[string]string{
		RestoreCancelled: "CANCELLED",
		"it was cancelled before its copy found the disk blank" + held:                                                    "CANCELLED_HELD",
		"it was cancelled before its copy started; it may hold data it was not made from":                                 "CANCELLED_HELD",
		"the virtual machine was found running while its disks were filled" + held:                                        "VM_RUNNING",
		"it was found running before its disks were filled; they may hold data it was not made from":                      "VM_RUNNING",
		"its disk was found attached before it was filled (Attached); it may hold data":                                   "DISK_ATTACHED",
		"whether the virtual machine is stopped could not be read for 10m0s" + held:                                       "VM_STATE_UNREADABLE",
		"its copy could not be started for 10m0s; it may hold data it was not made from":                                  "JOB_NOT_MADE",
		"its copy could not be read for 10m0s" + held:                                                                     "JOB_UNREADABLE",
		"its copy went away before it ended" + held:                                                                       "JOB_GONE",
		"its copy made no progress for 10m0s before it found the disk blank" + held:                                       "STALLED",
		"its copy made no progress for 10m0s before it found the disk blank; its pod did not start (ErrImagePull)" + held: "POD_NOT_STARTED",
		"no progress for 10m0s": "STALLED",
		fmt.Errorf("%w: a byte near offset 0 of disk 1 is not zero; nothing was written", mover.ErrTargetHasData).Error() + " (volume data (disk 1))": "DISK_HAS_DATA",
		fmt.Errorf("%w: disk 0 of the backup is 2 bytes, its volume 1", mover.ErrTargetSize).Error():                                                  "DISK_TOO_SMALL",
		mover.ErrOtherStore.Error():                               "STORE_OTHER",
		"the volume's disk is Failed for more than 30m0s":         "DISK_NOT_READY",
		"its root disk (disk 0) is Failed":                        "DISK_NOT_READY",
		"its volume data (disk 1) is Missing":                     "DISK_NOT_READY",
		"the mover failed; it may hold data it was not made from": "MOVER_FAILED",
		domain.FailMoverJob + " (BackoffLimitExceeded)" + held:    "MOVER_FAILED",
		domain.FailMoverPod + held:                                "MOVER_FAILED",
		domain.FailVMNotMade:                                      "VM_NOT_MADE",
		fmt.Errorf("%w: %w", mover.ErrStoreRead, errors.New("read x: input/output error")).Error() + " (root disk (disk 0))": "STORE_UNREADABLE",
		fmt.Errorf("%w: disk 1", mover.ErrReadBack).Error() + " (volume data (disk 1))":                                      "READ_BACK_DIFFERS",
		domain.FailBlankDiskNotMade: "DISK_NOT_READY",
		"":                          "",
		"something else":            "UNKNOWN",
	} {
		if got := RestoreReason(message); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
}

// What an older mover wrote, before it told a failed read and a volume read back wrong from a file that differs, is
// read as what it was: its words for those come after ErrChecksum's.
func TestOlderMoverWords(t *testing.T) {
	older := mover.ErrChecksum.Error()
	for message, want := range map[string]string{
		older + ": read /store/b-1/disk-0.img.gz: stale NFS file handle": "STORE_UNREADABLE",
		older + ": disk 0 read back is not the backup's disk":            "READ_BACK_DIFFERS",
		older + ": gzip: invalid header":                                 "CHECKSUM",
		older + ": flate: corrupt input before offset 5":                 "CHECKSUM",
		older + ": the disk's SHA-256 differs":                           "CHECKSUM",
	} {
		if got := RestoreReason(message); got != want {
			t.Errorf("restore %q: %q, want %q", message, got, want)
		}
		if want == "READ_BACK_DIFFERS" {
			continue // a backup does not fill a volume
		}
		if got := BackupReason(message); got != want {
			t.Errorf("backup %q: %q, want %q", message, got, want)
		}
	}
}

// Every code a failure can have is said on the screens, in each language: a failure is not shown without its reason.
func TestEveryReasonIsSaid(t *testing.T) {
	words, err := os.ReadFile("../../../frontend/src/i18n.ts")
	if err != nil {
		t.Skipf("no screens here: %v", err)
	}
	codes := []string{unknownReason, "CANCELLED", "DISK_NOT_READY"}
	for _, list := range [][]reasonRule{moverReasons, backupReasons, restoreReasons} {
		for _, r := range list {
			codes = append(codes, r.code)
		}
	}
	for _, code := range codes {
		if n := strings.Count(string(words), "\n  why"+code+": "); n != 2 {
			t.Errorf("%s is said %d times, want 2 (Korean and English)", code, n)
		}
	}
}
