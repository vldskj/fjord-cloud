package domain

// The words a backup's statusMessage and a volume's or VM's restoreError are made of, as the backup line, the mover's
// Job and a restore write them. They are kept here so that what writes them and what reads a reason code from them
// (store's BackupReason and RestoreReason) use the same words. A phrase that ends in a space is followed by more.
const (
	// A backup's.
	FailVMRunningInBackup = "the virtual machine was found running while it was backed up"
	FailVMNotStopped      = "the virtual machine was not stopped for "
	FailJobNotMade        = "the mover's Job could not be made for "
	FailJobUnreadable     = "the mover's Job could not be read for "
	FailJobGone           = "the mover's Job went away before it ended"
	FailNoProgress        = "no progress for "
	FailResultUnreadable  = "the mover's result could not be read"
	FailCopiedSome        = "the mover copied "
	FailVolumeDisk        = "the volume's disk is "

	// A backup's and a restore's.
	FailVMStateUnreadable = "whether the virtual machine is stopped could not be read for "
	FailPodNotStarted     = "; its pod did not start ("
	FailMover             = "the mover failed"
	FailMoverJob          = "the mover's Job failed"
	FailMoverPod          = "the mover's pod failed"
	FailLogUnreadable     = "; its log could not be read"

	// A restore's.
	FailCancelledStateUnreadable = "it was cancelled while whether the virtual machine is stopped could not be read"
	FailVMRunningInRestore       = "the virtual machine was found running while its disks were filled"
	FailVMRunningBeforeFill      = "it was found running before its disks were filled; they may hold data it was not made from"
	FailCancelledBeforeStart     = "it was cancelled before its copy started"
	FailCopyNotStarted           = "its copy could not be started for "
	FailCancelledCopyUnreadable  = "it was cancelled while its copy could not be read"
	FailCopyUnreadable           = "its copy could not be read for "
	FailCopyGone                 = "its copy went away before it ended"
	FailCancelledBeforeBlank     = "it was cancelled before its copy found the disk blank"
	FailCopyStalled              = "its copy made no progress for "
	FailDiskAttached             = "its disk was found attached before it was filled ("
	FailVMNotMade                = "it could not be made in the cluster"
	FailBlankDiskNotMade         = "the blank disk could not be made"
	FailMayHoldData              = "; it may hold data it was not made from"
	FailPartlyFilled             = ", or be partly filled"
)

// FailDiskNotReady is why a VM made from a backup could not be filled: its disk, named as the backup line names it,
// is not ready.
func FailDiskNotReady(disk, status string) string { return "its " + disk + " is " + status }

// The words an image's statusMessage and a revert's revertError are made of, where this console writes them; store's
// ImageReason and RevertReason read a code from them, and from what CDI and the snapshot driver write.
const (
	FailImageUploadBroken    = "업로드가 끊겼습니다"
	FailImageUploadMismatch  = "올린 파일이 등록한 파일과 다릅니다"
	FailImageDataLost        = "이미지 데이터가 사라졌습니다"
	FailImageSnapshotGone    = "원본 스냅샷이 사라졌습니다"
	FailImageSnapshotFailed  = "원본 스냅샷을 만들지 못했습니다"
	FailImageFormatRefused   = "쓸 수 없는 형식입니다. qcow2, raw, iso 파일 하나로 다시 등록하세요"
	FailImageImport          = "the image import failed"
	FailImageCacheNotCreated = "the image cache could not be created: "
	FailRevertDiskNotMade    = "the cluster could not make the new disk"
)
