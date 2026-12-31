package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/mover"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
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
	codes := []string{unknownReason, "CANCELLED", "DISK_NOT_READY", "IMAGE_URL_NOT_FOUND", "IMAGE_URL_UNREACHABLE", "IMAGE_URL_REFUSED"}
	for _, list := range [][]reasonRule{moverReasons, backupReasons, restoreReasons, imageReasons, snapshotReasons, revertReasons} {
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

// The words CDI v1.67.0 and our image cache give a failed image, as they come: a new CDI that words them otherwise
// shows here. CDI's are the importer pod's termination message (cmd/cdi-importer/importer.go:156, :326) and what its
// controller makes of it (pkg/controller/util.go:413-421).
func TestImageReason(t *testing.T) {
	for message, want := range map[string]string{
		"Unable to connect to http data source: expected status code 200, got 404. Status: 404 Not Found":         "IMAGE_URL_NOT_FOUND",
		"Unable to connect to http data source: expected status code 200, got 403. Status: 403 Forbidden":         "IMAGE_URL_REFUSED",
		"Unable to connect to http data source: expected status code 200, got 410. Status: 410 Gone":              "IMAGE_URL_NOT_FOUND",
		"Unable to connect to http data source: expected status code 200, got 401. Status: 401 Unauthorized":      "IMAGE_URL_REFUSED",
		"Unable to connect to http data source: expected status code 200, got 429. Status: 429 Too Many Requests": "IMAGE_URL_REFUSED",
		// The address is the user's: words in it are not read.
		`Unable to connect to http data source: HTTP request errored: Get "http://images.test/a?x=no+space+left+on+device": dial tcp: connection refused`: "IMAGE_URL_UNREACHABLE",
		`Unable to connect to http data source: HTTP request errored: Get "http://images.test/Invalid format /disk quota exceeded": EOF`:                  "IMAGE_URL_UNREACHABLE",
		"Unable to connect to http data source: expected status code 200, got 503. Status: 503 Service Unavailable":                                       "IMAGE_URL_UNREACHABLE",
		`Unable to connect to http data source: HTTP request errored: Get "http://images.test/a.img": dial tcp: lookup images.test: no such host`:         "IMAGE_URL_UNREACHABLE",
		"Unable to process data: Unable to transfer source data to scratch space: unexpected EOF":                                                         "IMAGE_DOWNLOAD_BROKEN",
		"Unable to process data: Invalid format vmdk for image /scratch/tmpimage":                                                                         "IMAGE_FORMAT",
		"Unable to process data: Image /scratch/tmpimage is invalid because it has invalid backing file base.qcow2":                                       "IMAGE_FORMAT",
		"Unable to process data: Unable to transfer source data to scratch space: could not create gzip reader: gzip: invalid header":                     "IMAGE_FORMAT",
		"Unable to process data: Unable to convert source data to target format: Conversion to Raw failed: exit status 1":                                 "IMAGE_FORMAT",
		"Unable to process data: unable to determine original qcow2 file size from {}":                                                                    "IMAGE_FORMAT",
		"DataVolume too small to contain image": "IMAGE_TOO_LARGE",
		"Unable to process data: virtual image size 2147483648 is larger than the reported available storage 1073741824. A larger PVC is required": "IMAGE_TOO_LARGE",
		"Unable to process data: Unable to convert source data to target format: write /data/disk.img: no space left on device":                    "IMAGE_TOO_LARGE",
		"업로드가 끊겼습니다":          "IMAGE_UPLOAD_BROKEN",
		"올린 파일이 등록한 파일과 다릅니다": "IMAGE_UPLOAD_MISMATCH",
		"이미지 데이터가 사라졌습니다":     "IMAGE_DATA_LOST",
		"원본 스냅샷이 사라졌습니다":      "SOURCE_SNAPSHOT_GONE",
		"원본 스냅샷을 만들지 못했습니다":   "SOURCE_SNAPSHOT_FAILED",
		`the image cache could not be created: DataVolume.cdi.kubevirt.io "image-a" is invalid: spec: Required value`: "IMAGE_CACHE_NOT_MADE",
		"the image import failed": "IMAGE_IMPORT_FAILED",
		"쓸 수 없는 형식입니다. qcow2, raw, iso 파일 하나로 다시 등록하세요": "IMAGE_FORMAT",
		// CDI v1.67.0's upload server, for a file it got whole (pkg/uploadserver/uploadserver.go handleStreamError).
		"Saving stream failed: Unable to process data: Invalid format vmdk for image /scratch/tmpimage":                            "IMAGE_FORMAT",
		"Saving stream failed: effective image size is larger than the reported available storage: write: no space left on device": "IMAGE_TOO_LARGE",
		"Saving stream failed: Unable to transfer source data to scratch space: unexpected EOF":                                    "UNKNOWN",
		"something new": "UNKNOWN",
		"":              "",
	} {
		if got := ImageReason(message); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
}

// The words a failed VolumeSnapshot has, as snapshot-controller and csi-snapshotter v8.4.0 and csi-driver-nfs v4.13.3
// give them (external-snapshotter pkg/sidecar-controller/snapshot_controller.go:147, :381, pkg/common-controller/
// snapshot_controller.go; csi-driver-nfs pkg/nfs/controllerserver.go:362-411).
func TestSnapshotReason(t *testing.T) {
	took := `Failed to check and update snapshot content: failed to take snapshot of the volume nfs.test#share#pvc-1##: "rpc error: code = `
	for message, want := range map[string]string{
		took + `Internal desc = failed to create archive for snapshot: exit status 1: tar: ./disk.img: file changed as we read it` + "\n\"": "SNAPSHOT_COPY_FAILED",
		took + `Internal desc = failed to create archive for snapshot: signal: killed"`:                                                     "SNAPSHOT_COPY_FAILED",
		took + `Internal desc = failed to make subdirectory: mkdir /tmp/snap/x: permission denied"`:                                         "SNAPSHOT_COPY_FAILED",
		took + `Internal desc = failed to mount snapshot nfs server: rpc error: code = Internal desc = mount failed: exit status 32"`:       "SNAPSHOT_STORAGE_UNREACHABLE",
		took + `Internal desc = failed to mount src nfs server: mount failed: exit status 32"`:                                              "SNAPSHOT_STORAGE_UNREACHABLE",
		took + `NotFound desc = failed to create source volume: invalid volume id: x"`:                                                      "SNAPSHOT_SOURCE_MISSING",
		"PVC source for snapshot snapshot-1 is missing":                                                                                     "SNAPSHOT_SOURCE_MISSING",
		"VolumeSnapshotContent is missing":                                           "SNAPSHOT_RECORD_LOST",
		"VolumeSnapshotContent is not bound to the VolumeSnapshot correctly":         "SNAPSHOT_RECORD_LOST",
		"Snapshot failed to bind VolumeSnapshotContent, the object has been changed": "SNAPSHOT_RECORD_LOST",
		"Failed to create snapshot content with error snapshot controller failed":    "SNAPSHOT_RECORD_LOST",
		"Snapshot status update failed, the server is busy":                          "UNKNOWN",
		// What csi-snapshotter v8.4.0 does not take for a final failure, and tries again (isCSIFinalError).
		took + `DeadlineExceeded desc = context deadline exceeded"`:                           "SNAPSHOT_SLOW",
		took + `Unavailable desc = connection error: desc = "transport: error while dialing"`: "SNAPSHOT_RETRYING",
		took + `Aborted desc = An operation with the given Volume ID x already exists"`:       "SNAPSHOT_RETRYING",
		took + `ResourceExhausted desc = too many"`:                                           "SNAPSHOT_RETRYING",
		"": "",
	} {
		if got := SnapshotReason(message); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
}

// A failed revert's words: CDI v1.67.0 fails a DataVolume made from a snapshot only when its claim is lost
// (pkg/controller/datavolume/conditions.go:147-148), and the console says the rest itself.
func TestRevertReason(t *testing.T) {
	for message, want := range map[string]string{
		"Claim Lost":                 "REVERT_DISK_LOST",
		domain.FailRevertDiskNotMade: "REVERT_NOT_MADE",
		"something new":              "UNKNOWN",
		"":                           "",
	} {
		if got := RevertReason(message); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
}

// The words this console writes as a failed image's statusMessage are each a constant of domain's that a code is read
// from, never words written where the image is failed: a member would read those as UNKNOWN.
func TestEveryImageFailureOfOursHasACode(t *testing.T) {
	fset := token.NewFileSet()
	failures, err := parser.ParseFile(fset, "../domain/failures.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ours := 0
	ast.Inspect(failures, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Values) != 1 || !strings.HasPrefix(spec.Names[0].Name, "FailImage") {
			return true
		}
		words, _ := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
		ours++
		if code := ImageReason(words); code == "" || code == unknownReason {
			t.Errorf("domain.%s %q is read as %q", spec.Names[0].Name, words, code)
		}
		return true
	})
	if ours < 7 {
		t.Fatalf("found %d of domain's image failures", ours)
	}
	// Where an image is failed: the image cache, an upload, and what the API does to old images when it starts.
	for _, file := range []string{"../kubevirt/image_cache.go", "../httpapi/image_upload.go", "../../cmd/api/main.go"} {
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			var words ast.Expr
			switch n := n.(type) {
			case *ast.CallExpr:
				name := ""
				switch fun := n.Fun.(type) {
				case *ast.Ident:
					name = fun.Name
				case *ast.SelectorExpr:
					name = fun.Sel.Name
				}
				if (name == "fail" || name == "FailImageUpload") && len(n.Args) > 0 {
					words = n.Args[len(n.Args)-1]
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "StatusMessage" {
					words = n.Value
				}
			}
			for words != nil {
				if binary, ok := words.(*ast.BinaryExpr); ok {
					words = binary.X // the words a message begins with
					continue
				}
				if literal, ok := words.(*ast.BasicLit); ok && literal.Kind == token.STRING {
					t.Errorf("%s: an image fails with words of its own, %s, not domain's", fset.Position(literal.Pos()), literal.Value)
				}
				break
			}
			return true
		})
	}
}
