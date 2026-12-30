package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/mover"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// BackupLineStore is what the backup line keeps in the database.
type BackupLineStore interface {
	CurrentBackupWork(ctx context.Context) (storepkg.LineWork, error)
	NextBackupWork(ctx context.Context, skip ...string) (domain.BackupWork, bool, error)
	StartBackupWork(ctx context.Context, w domain.BackupWork) error
	StartCheckWork(ctx context.Context, mark bool) error
	MarkWorkStarted(ctx context.Context, id string) error
	RecordWorkProgress(ctx context.Context, id string, bytes int64) error
	SetWorkOutcome(ctx context.Context, id string, failure string, result string) error
	FinishBackup(ctx context.Context, id string, disks []domain.BackupDisk, failure string) error
	FinishBackupDelete(ctx context.Context, id string) error
	FailBackupDelete(ctx context.Context, id string, why string) error
	FinishRestore(ctx context.Context, volumeID string, failure string) error
	FailQueuedRestore(ctx context.Context, volumeID string, why string) error
	HoldRestore(ctx context.Context, volumeID string, why string) error
	HoldQueuedRestore(ctx context.Context, volumeID string, why string) error
	FinishVMRestore(ctx context.Context, vmID string, failure string) error
	ListUnfinishedVMRestores(ctx context.Context) ([]domain.BackupWork, error)
	FailQueuedVMRestore(ctx context.Context, vmID string, why string) error
	HoldVMRestore(ctx context.Context, vmID string, why string) error
	HoldQueuedVMRestore(ctx context.Context, vmID string, why string) error
	ListUnfinishedRestores(ctx context.Context) ([]domain.Volume, error)
	ListAllBackups(ctx context.Context) ([]domain.Backup, error)
	FinishCheck(ctx context.Context) error
	GetBackupStore(ctx context.Context) (domain.BackupStoreState, error)
	AdoptStoreID(ctx context.Context, id string) (string, error)
	RecordStoreCheck(ctx context.Context, c storepkg.StoreCheck, why string) error
	DeleteVolume(ctx context.Context, projectID string, id string, clusterDelete func(domain.Volume) error) error
}

// MoverJobs starts and reads the mover's Jobs in the cluster.
type MoverJobs interface {
	StartBackup(ctx context.Context, b domain.Backup, reservePercent int64, storeID string) (string, error)
	StartRestore(ctx context.Context, b domain.Backup, v domain.Volume, storeID string) (string, error)
	StartVMRestore(ctx context.Context, b domain.Backup, vm domain.VirtualMachine, volumes []domain.Volume, storeID string) (string, error)
	StartDelete(ctx context.Context, b domain.Backup, storeID string) (string, error)
	StartCheck(ctx context.Context, mark bool) (string, error)
	State(ctx context.Context, name string) (kubevirt.MoverState, error)
	Remove(ctx context.Context, name string) (bool, error)
	StoreStorage(ctx context.Context, diskClaim string) string
	// DisksStorage is StoreStorage for the disks VMs are given, without one of them, and why it cannot be told.
	DisksStorage(ctx context.Context) (storage, why string)
}

// volumeDeleter deletes a volume's disks in the cluster.
type volumeDeleter interface {
	DeleteVolume(ctx context.Context, v domain.Volume) error
}

const (
	// backupStallAfter is how long a copy may go without progress before it is given up.
	backupStallAfter = 10 * time.Minute
	// backupStuckAfter is how long a Job that was asked to go may stay before the console says so.
	backupStuckAfter = 10 * time.Minute
	// backupCheckEvery is how often the store is checked, and backupCheckRetry how soon a failed check is tried again.
	backupCheckEvery = 6 * time.Hour
	backupCheckRetry = time.Minute
	// cancelled is the outcome of work that was cancelled.
	cancelled = storepkg.RestoreCancelled
	// restoreCreatingFor is how long a volume's blank disk may be made before its restore fails, and
	// restoreMissingFor how long one not found is waited for, as it may not have been asked of the cluster yet.
	restoreCreatingFor = 30 * time.Minute
	restoreMissingFor  = 2 * time.Minute
	// heldResult is the result of a restore whose volume may hold data it was not filled with: it is kept, held.
	heldResult = `{"held":true}`
	// skipAtMost is how many restores whose disks are not ready one round passes over.
	skipAtMost = 100
)

// BackupLineStatus is what the console tells of the line.
type BackupLineStatus struct {
	// Storage says whether the store is on the disks' storage, as last told by their storage class or a backup's disk.
	Storage string `json:"storage"`
	// Stuck is true when a Job that was asked to go has stayed for a while: its pod does not stop, as on an NFS server
	// that does not answer. Nothing else goes until it does.
	Stuck      bool       `json:"stuck"`
	StuckSince *time.Time `json:"stuckSince,omitempty"`
}

// BackupLine copies disks to and from the backup store, one at a time: it takes the next work, starts its Job, follows
// it, keeps how it ended, and only once its pod is gone frees the slot and the volume.
type BackupLine struct {
	store   BackupLineStore
	jobs    MoverJobs
	volumes VolumeStateReader
	disks   volumeDeleter
	// reservePercent of the store is kept free; 0 follows its storage.
	reservePercent int64
	// vms tells whether a VM is stopped, for the backups of VMs; without it they do not start.
	vms vmHaltedReader

	mu     sync.Mutex
	status BackupLineStatus
	// storageReadAt is when the disks' storage was last read for status.Storage; storageWhy, why it could not be told
	// then, as last logged.
	storageReadAt time.Time
	storageWhy    string
}

func NewBackupLine(store BackupLineStore, jobs MoverJobs, volumes VolumeStateReader, disks volumeDeleter, reservePercent int64) *BackupLine {
	return &BackupLine{store: store, jobs: jobs, volumes: volumes, disks: disks, reservePercent: reservePercent,
		status: BackupLineStatus{Storage: kubevirt.StoreStorageUnknown}}
}

// vmHaltedReader tells whether a VM is stopped: halted, with no instance; and of a VM made from a backup, whether its
// blank disks are made.
type vmHaltedReader interface {
	VirtualMachineHalted(ctx context.Context, vmID string) (bool, error)
	VMDiskStates(ctx context.Context, vm domain.VirtualMachine, volumes []domain.Volume) ([]kubevirt.VolumeState, error)
}

// WatchVMs has the line read whether VMs are stopped, which a VM's backup needs to start and to go on.
func (l *BackupLine) WatchVMs(vms vmHaltedReader) { l.vms = vms }

// vmStillStopped says how a VM's backup goes on. Its copy starts only once the VM is seen stopped (wait is true
// until then), and is given up when that is not seen for a while. Once started, a VM found running fails it, as the
// copy may hold disks read while they changed; a VM that cannot be read then is read again next round, and fails it
// once that has gone on for the stall time.
func (l *BackupLine) vmStillStopped(ctx context.Context, cur storepkg.LineWork, stalled bool) (failure string, ended, wait bool, err error) {
	halted, err := false, errors.New("the line cannot tell whether VMs are stopped")
	if l.vms != nil {
		halted, err = l.vms.VirtualMachineHalted(ctx, cur.Backup.SourceID)
	}
	switch {
	case err == nil && halted:
		return "", false, false, nil
	case err == nil && cur.Started:
		return "the virtual machine was found running while it was backed up", true, false, nil
	case stalled && err != nil:
		log.Printf("backup %s: read whether VM %s is stopped: %v", cur.Backup.ID, cur.Backup.SourceID, err)
		return "whether the virtual machine is stopped could not be read for " + backupStallAfter.String(), true, false, nil
	case cur.Started:
		return "", false, false, err
	case stalled:
		return "the virtual machine was not stopped for " + backupStallAfter.String(), true, false, nil
	}
	return "", false, true, nil
}

// Status is what the console tells of the line.
func (l *BackupLine) Status() BackupLineStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

func (l *BackupLine) Run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		err := crash.Call("backup line", func() error { return l.round(ctx) })
		readonly.Round("backup line", err)
		if err != nil {
			log.Printf("backup line: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (l *BackupLine) round(ctx context.Context) error {
	l.readStorage(ctx)
	cur, err := l.store.CurrentBackupWork(ctx)
	if err != nil {
		return err
	}
	if readonly.On() {
		return l.listWork(ctx, cur)
	}
	if !cur.Busy {
		if started, err := l.startNext(ctx); err != nil || !started {
			return err
		}
		if cur, err = l.store.CurrentBackupWork(ctx); err != nil || !cur.Busy {
			return err
		}
	}
	return l.follow(ctx, cur)
}

const (
	// storageRetry is how soon the disks' storage is read again while it cannot be told; storageRefresh, once it can.
	storageRetry   = time.Minute
	storageRefresh = 10 * time.Minute
)

// storageReadTimeout bounds a read of the disks' storage, which every round may do: a cluster that takes the
// connection and does not answer would hold the line up.
var storageReadTimeout = 10 * time.Second

// readStorage reads whether the store is on the disks' storage when that is due, so a line that has started no
// backup, as after the API started again, tells it as well.
func (l *BackupLine) readStorage(ctx context.Context) {
	l.mu.Lock()
	every := storageRefresh
	if l.status.Storage == kubevirt.StoreStorageUnknown {
		every = storageRetry
	}
	due := l.storageReadAt.IsZero() || time.Since(l.storageReadAt) >= every
	l.mu.Unlock()
	if !due {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, storageReadTimeout)
	storage, why := l.jobs.DisksStorage(readCtx)
	cancel()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.storageReadAt = time.Now()
	l.keepStorage(storage)
	if why != l.storageWhy {
		if why != "" {
			log.Printf("backup store: whether it is on the disks' storage cannot be told: %s", why)
		}
		l.storageWhy = why
	}
}

// keepStorage keeps what is now known of the store's storage: one that cannot be told does not hide what was. The
// caller holds mu.
func (l *BackupLine) keepStorage(storage string) {
	if storage != kubevirt.StoreStorageUnknown {
		l.status.Storage = storage
	}
}

// startNext takes the slot for what is to be done next, and says whether it did: a check of the store when one is due,
// else the next work, when the disk it works on is ready.
func (l *BackupLine) startNext(ctx context.Context) (bool, error) {
	st, err := l.store.GetBackupStore(ctx)
	if err != nil {
		return false, err
	}
	due := st.CheckedAt == nil || st.CheckAge >= backupCheckEvery || (st.CheckError != "" && st.CheckAge >= backupCheckRetry)
	if due {
		err := l.store.StartCheckWork(ctx, st.StoreID == "")
		return err == nil, ignoreBusy(err)
	}
	var skip []string
	for range skipAtMost {
		w, ok, err := l.store.NextBackupWork(ctx, skip...)
		if err != nil || !ok {
			return false, err
		}
		if w.Kind == storepkg.BackupWorkRestoreVM {
			ready, err := l.vmDisksReady(ctx, w)
			if err != nil {
				return false, err
			}
			if !ready {
				skip = append(skip, w.VM.ID)
				continue
			}
			if err := l.store.StartBackupWork(ctx, w); err != nil {
				return false, ignoreBusy(err)
			}
			return true, nil
		}
		notReady, state, err := l.diskReady(ctx, w)
		if err != nil {
			return false, err
		}
		if w.Kind == storepkg.BackupWorkRestore && notReady != "" {
			if err := l.notReadyRestore(ctx, w, state, notReady); err != nil {
				return false, err
			}
			skip = append(skip, w.Volume.ID)
			continue
		}
		if err := l.store.StartBackupWork(ctx, w); err != nil {
			return false, ignoreBusy(err)
		}
		if notReady != "" {
			// A backup of a volume that is not there to read ends here, without a Job.
			return true, l.store.SetWorkOutcome(ctx, w.Backup.ID, notReady, "")
		}
		return true, nil
	}
	return false, nil
}

// diskReady says why the disk a restore fills or a backup reads is not ready, empty when it is.
func (l *BackupLine) diskReady(ctx context.Context, w domain.BackupWork) (string, kubevirt.VolumeState, error) {
	if w.Kind != storepkg.BackupWorkRestore && w.Kind != storepkg.BackupWorkBackup {
		return "", kubevirt.VolumeState{}, nil
	}
	// A VM's disks are read once the VM is seen stopped; a disk not there keeps its copy from starting, which is then
	// given up for making no progress.
	if w.Kind == storepkg.BackupWorkBackup && w.Backup.Kind == domain.BackupKindVM {
		return "", kubevirt.VolumeState{}, nil
	}
	v := w.Volume
	if w.Kind == storepkg.BackupWorkBackup {
		v = domain.Volume{ID: w.Backup.SourceID, ProjectID: w.Backup.ProjectID, DiskGeneration: w.Backup.SourceDiskGeneration}
	}
	states, err := l.volumes.VolumeStates(ctx, []domain.Volume{v})
	if err != nil {
		return "", kubevirt.VolumeState{}, err
	}
	state, ok := states[v.ID]
	if !ok {
		state = kubevirt.VolumeState{Status: kubevirt.VolumeMissing}
	}
	if state.Status == kubevirt.VolumeAvailable {
		return "", state, nil
	}
	// The cluster's words for why stay in the server's log: they may name its nodes and servers.
	if state.Message != "" {
		log.Printf("backup line: disk of volume %s is %s: %s", v.ID, state.Status, state.Message)
	}
	return fmt.Sprintf("the volume's disk is %s", state.Status), state, nil
}

// vmDisksReady says whether a VM made from a backup can be filled now: its blank disks are made, and it is stopped.
// One whose disk is not made is waited for a while, then fails; one whose disk failed fails; one found started may
// have written to its disks, so it is held.
func (l *BackupLine) vmDisksReady(ctx context.Context, w domain.BackupWork) (bool, error) {
	if l.vms == nil {
		return false, nil
	}
	states, err := l.vms.VMDiskStates(ctx, w.VM, w.Volumes)
	if err != nil {
		return false, err
	}
	for i, st := range states {
		why := fmt.Sprintf("its %s is %s", vmDiskName(w.VM, w.Volumes, i), st.Status)
		if st.Message != "" && st.Status != kubevirt.VolumeAvailable {
			log.Printf("backup line: disk %d of VM %s is %s: %s", i, w.VM.ID, st.Status, st.Message)
		}
		switch {
		case st.Status == kubevirt.VolumeAvailable:
			continue
		case st.Status == kubevirt.VolumeFailed:
			return false, l.store.FailQueuedVMRestore(ctx, w.VM.ID, why)
		case st.Status == kubevirt.VolumeCreating && w.Age >= restoreCreatingFor:
			return false, l.store.FailQueuedVMRestore(ctx, w.VM.ID, fmt.Sprintf("%s for more than %s", why, restoreCreatingFor))
		case st.Status == kubevirt.VolumeMissing && w.Age >= restoreMissingFor:
			return false, l.store.FailQueuedVMRestore(ctx, w.VM.ID, why)
		}
		return false, nil
	}
	halted, err := l.vms.VirtualMachineHalted(ctx, w.VM.ID)
	if err != nil || halted {
		return halted, err
	}
	return false, l.store.HoldQueuedVMRestore(ctx, w.VM.ID, "it was found running before its disks were filled; they may hold data it was not made from")
}

// vmDiskName names disk i of a VM made from a backup, as the mover numbers them: 0 is its root disk.
func vmDiskName(vm domain.VirtualMachine, volumes []domain.Volume, i int) string {
	if i == 0 {
		return "root disk (disk 0)"
	}
	if i <= len(volumes) {
		return fmt.Sprintf("volume %s (disk %d)", volumes[i-1].Name, i)
	}
	return fmt.Sprintf("disk %d", i)
}

// diskNumber finds the disks the mover names, "disk 1" apart from "disk 10".
var diskNumber = regexp.MustCompile(`\bdisk (\d+)\b`)

// namedDisks adds to what the mover says of a VM's disks, by number, which disk each is.
func namedDisks(message string, cur storepkg.LineWork) string {
	if cur.Kind != storepkg.BackupWorkRestoreVM {
		return message
	}
	said := map[string]bool{}
	for _, n := range diskNumber.FindAllStringSubmatch(message, -1) {
		said[n[1]] = true
	}
	var names []string
	for i := range len(cur.Volumes) + 1 {
		if said[strconv.Itoa(i)] {
			names = append(names, vmDiskName(cur.VM, cur.Volumes, i))
		}
	}
	if len(names) == 0 {
		return message
	}
	return message + " (" + strings.Join(names, ", ") + ")"
}

// notReadyRestore settles a restore whose blank disk is not ready, which the line then passes over. One being made,
// or not found yet, is waited for a while, then fails; one that failed fails. Any other is in use, so may hold
// someone's data: it is held, and never deleted by the line.
func (l *BackupLine) notReadyRestore(ctx context.Context, w domain.BackupWork, state kubevirt.VolumeState, notReady string) error {
	switch state.Status {
	case kubevirt.VolumeCreating:
		if w.Age < restoreCreatingFor {
			return nil
		}
		return l.store.FailQueuedRestore(ctx, w.Volume.ID, fmt.Sprintf("%s for more than %s", notReady, restoreCreatingFor))
	case kubevirt.VolumeMissing:
		if w.Age < restoreMissingFor {
			return nil
		}
		return l.store.FailQueuedRestore(ctx, w.Volume.ID, notReady)
	case kubevirt.VolumeFailed:
		return l.store.FailQueuedRestore(ctx, w.Volume.ID, notReady)
	}
	return l.store.HoldQueuedRestore(ctx, w.Volume.ID, "its disk was found attached before it was filled ("+state.Status+
		"); it may hold data it was not made from")
}

// listWork, in read-only mode, starts nothing: it lists what the line would do, by the IDs of what it works on.
func (l *BackupLine) listWork(ctx context.Context, cur storepkg.LineWork) error {
	if cur.Busy && !(cur.Kind == storepkg.BackupWorkRestore && cur.Volume.RestoreState == domain.RestoreCancelling) &&
		!(cur.Kind == storepkg.BackupWorkRestoreVM && cur.VM.RestoreState == domain.RestoreCancelling) {
		readonly.Would("change", "follow the backup line's %s %s, and end it", cur.Kind, cur.ID)
	}
	st, err := l.store.GetBackupStore(ctx)
	if err != nil {
		return err
	}
	if st.CheckedAt == nil || st.CheckAge >= backupCheckEvery || (st.CheckError != "" && st.CheckAge >= backupCheckRetry) {
		readonly.Would("create", "a Job to check the backup store")
	}
	restores, err := l.store.ListUnfinishedRestores(ctx)
	if err != nil {
		return err
	}
	for _, v := range restores {
		if v.RestoreState == domain.RestoreCancelling {
			readonly.Would("delete", "volume %s of project %s and its disk, whose restore from backup %s was cancelled, once its Job is gone"+
				" (or keep it, held, when its copy had not found the disk blank)", v.ID, v.ProjectID, v.SourceBackupID)
			continue
		}
		readonly.Would("create", "a Job to fill volume %s of project %s from backup %s (%s)", v.ID, v.ProjectID, v.SourceBackupID, v.RestoreState)
	}
	vmRestores, err := l.store.ListUnfinishedVMRestores(ctx)
	if err != nil {
		return err
	}
	for _, w := range vmRestores {
		what := fmt.Sprintf("virtual machine %s (%d disks) of project %s from backup %s", w.VM.ID, len(w.Volumes)+1, w.VM.ProjectID, w.Backup.ID)
		if w.VM.RestoreState == domain.RestoreCancelling {
			readonly.Would("delete", "the Job filling %s, once it has stopped, and keep it failed or held", what)
			continue
		}
		readonly.Would("create", "a Job to fill %s (%s)", what, w.VM.RestoreState)
	}
	backups, err := l.store.ListAllBackups(ctx)
	if err != nil {
		return err
	}
	for _, b := range backups {
		if b.Kind == domain.BackupKindVM {
			what := fmt.Sprintf("virtual machine %s (%d disks) of project %s into backup %s", b.SourceID, len(b.Parts), b.ProjectID, b.ID)
			switch b.Status {
			case domain.BackupQueued, domain.BackupRunning:
				readonly.Would("create", "a Job to copy %s (%s)", what, b.Status)
			case domain.BackupCancelling:
				readonly.Would("delete", "the Job copying %s, then its files", what)
			case domain.BackupDeleting:
				readonly.Would("create", "a Job to delete the files of backup %s of project %s", b.ID, b.ProjectID)
			}
			continue
		}
		switch b.Status {
		case domain.BackupQueued, domain.BackupRunning:
			readonly.Would("create", "a Job to copy volume %s of project %s into backup %s (%s)", b.SourceID, b.ProjectID, b.ID, b.Status)
		case domain.BackupCancelling:
			readonly.Would("delete", "the Job copying volume %s of project %s, then the files of backup %s", b.SourceID, b.ProjectID, b.ID)
		case domain.BackupDeleting:
			readonly.Would("create", "a Job to delete the files of backup %s of project %s", b.ID, b.ProjectID)
		}
	}
	return nil
}

// ignoreBusy drops the errors of work that another round, or a cancel, got to first.
func ignoreBusy(err error) error {
	if errors.Is(err, storepkg.ErrBackupLineBusy) || errors.Is(err, storepkg.ErrBackupWorkGone) {
		return nil
	}
	return err
}

// follow moves the line's work on: it starts its Job, reads it, keeps how it ended, and once its pod is gone, ends it.
func (l *BackupLine) follow(ctx context.Context, cur storepkg.LineWork) error {
	name := kubevirt.MoverJobName(cur.Kind, cur.ID)
	if !cur.OutcomeSet {
		failure, result, ended, err := l.watch(ctx, cur)
		if err != nil {
			return err
		}
		if !ended {
			return nil
		}
		if err := l.store.SetWorkOutcome(ctx, cur.ID, failure, result); err != nil {
			return err
		}
		if cur, err = l.store.CurrentBackupWork(ctx); err != nil || !cur.Busy {
			return err
		}
	}
	// A Job that cannot even be asked to go holds the line as one whose pod does not go: it is told as stuck in time.
	gone, removeErr := l.jobs.Remove(ctx, name)
	gone = gone && removeErr == nil
	l.mu.Lock()
	if !gone && cur.OutcomeAge >= backupStuckAfter {
		if !l.status.Stuck {
			log.Printf("backup line: the pod of %s %s has not gone in %s", cur.Kind, cur.ID, backupStuckAfter)
			since := time.Now().Add(-cur.OutcomeAge)
			l.status.StuckSince = &since
		}
		l.status.Stuck = true
	} else if gone {
		l.status.Stuck, l.status.StuckSince = false, nil
	}
	l.mu.Unlock()
	if !gone {
		return removeErr
	}
	return l.end(ctx, cur)
}

// watch starts the work's Job when it has none, and reads it otherwise. ended says how it ended is known.
func (l *BackupLine) watch(ctx context.Context, cur storepkg.LineWork) (failure, result string, ended bool, err error) {
	if cur.Kind == storepkg.BackupWorkRestore || cur.Kind == storepkg.BackupWorkRestoreVM {
		return l.watchRestore(ctx, cur)
	}
	if cur.Backup.Status == domain.BackupCancelling {
		return cancelled, "", true, nil
	}
	stalled := cur.ProgressAge >= backupStallAfter
	if cur.Kind == storepkg.BackupWorkBackup && cur.Backup.Kind == domain.BackupKindVM {
		failure, ended, wait, err := l.vmStillStopped(ctx, cur, stalled)
		if err != nil || ended || wait {
			return failure, "", ended, err
		}
	}
	if !cur.Started {
		if stalled {
			return "the mover's Job could not be made for " + backupStallAfter.String(), "", true, nil
		}
		return "", "", false, l.startJob(ctx, cur)
	}
	s, err := l.jobs.State(ctx, kubevirt.MoverJobName(cur.Kind, cur.ID))
	if err != nil {
		// A Job that cannot be read is given up like one that makes no progress.
		if stalled {
			log.Printf("backup line: read the mover's Job of %s: %v", cur.ID, err)
			return "the mover's Job could not be read for " + backupStallAfter.String(), "", true, nil
		}
		return "", "", false, err
	}
	switch {
	case s.Gone:
		return "the mover's Job went away before it ended", "", true, nil
	case s.Done:
		return "", s.Result, true, nil
	case s.Failed:
		if s.Message == "" {
			s.Message = "the mover failed"
		}
		return shownFailure(s.Message), "", true, nil
	}
	return l.progress(ctx, cur, s, stalled)
}

// watchRestore is watch for a restore. Until its mover has said it found the disk blank, the disk may hold data that
// is not ours (as when the database was put back to before the volume was filled): however the restore ends then,
// cancelled included, the volume is held, never failed or deleted. After that, what is on the disk is ours.
func (l *BackupLine) watchRestore(ctx context.Context, cur storepkg.LineWork) (failure, result string, ended bool, err error) {
	hold := func(why string) (string, string, bool, error) {
		why += "; it may hold data it was not made from"
		if cur.Started {
			// Its copy may have found the disk blank and begun writing after it was last read.
			why += ", or be partly filled"
		}
		return why, heldResult, true, nil
	}
	stalled := cur.ProgressAge >= backupStallAfter
	cancelling := cur.Volume.RestoreState == domain.RestoreCancelling
	if cur.Kind == storepkg.BackupWorkRestoreVM {
		cancelling = cur.VM.RestoreState == domain.RestoreCancelling
		// A VM started meanwhile may have written to its disks, or be using what the copy wrote.
		if l.vms == nil {
			return "", "", false, errors.New("the line cannot tell whether VMs are stopped")
		}
		halted, err := l.vms.VirtualMachineHalted(ctx, cur.VM.ID)
		switch {
		case err != nil && cancelling:
			log.Printf("restore of VM %s, cancelled: read whether it is stopped: %v", cur.VM.ID, err)
			return hold("it was cancelled while whether the virtual machine is stopped could not be read")
		case err != nil && stalled:
			log.Printf("restore of VM %s: read whether it is stopped: %v", cur.VM.ID, err)
			return hold("whether the virtual machine is stopped could not be read for " + backupStallAfter.String())
		case err != nil:
			return "", "", false, err
		case !halted:
			return hold("the virtual machine was found running while its disks were filled")
		}
	}
	if !cur.Started {
		switch {
		case cancelling:
			return hold("it was cancelled before its copy started")
		case stalled:
			return hold("its copy could not be started for " + backupStallAfter.String())
		}
		return "", "", false, l.startJob(ctx, cur)
	}
	s, err := l.jobs.State(ctx, kubevirt.MoverJobName(cur.Kind, cur.ID))
	switch {
	case err != nil && cancelling:
		log.Printf("backup line: read the mover's Job of %s, cancelled: %v", cur.ID, err)
		return hold("it was cancelled while its copy could not be read")
	case err != nil && stalled:
		log.Printf("backup line: read the mover's Job of %s: %v", cur.ID, err)
		return hold("its copy could not be read for " + backupStallAfter.String())
	case err != nil:
		return "", "", false, err
	case s.Refused == kubevirt.RefusedHasData:
		return namedDisks(s.Message, cur), heldResult, true, nil
	case s.Gone:
		return hold("its copy went away before it ended")
	case cancelling && s.Blank:
		return cancelled, "", true, nil
	case cancelling:
		return hold("it was cancelled before its copy found the disk blank")
	case s.Done:
		return "", s.Result, true, nil
	case s.Failed && s.Blank:
		// Our own copy wrote to it, and did not finish: it is not to be used, nor tried again.
		return shownFailure(cmp.Or(s.Message, "the mover failed")), "", true, nil
	case s.Failed:
		return hold(cmp.Or(s.Message, "the mover failed"))
	case stalled && s.Progress <= cur.Progress && !s.Blank:
		return hold(fmt.Sprintf("its copy made no progress for %s before it found the disk blank", backupStallAfter) + waited(s))
	}
	return l.progress(ctx, cur, s, stalled)
}

func (l *BackupLine) startJob(ctx context.Context, cur storepkg.LineWork) error {
	if err := l.start(ctx, cur); err != nil {
		return err
	}
	return l.store.MarkWorkStarted(ctx, cur.ID)
}

// progress keeps how far a running Job got, and gives it up when it got no further for a while.
func (l *BackupLine) progress(ctx context.Context, cur storepkg.LineWork, s kubevirt.MoverState, stalled bool) (string, string, bool, error) {
	if s.Progress > cur.Progress {
		return "", "", false, l.store.RecordWorkProgress(ctx, cur.ID, s.Progress)
	}
	if stalled {
		return fmt.Sprintf("no progress for %s", backupStallAfter) + waited(s), "", true, nil
	}
	return "", "", false, nil
}

// waited says why a Job's pod did not start, when it said.
func waited(s kubevirt.MoverState) string {
	if s.Waiting == "" {
		return ""
	}
	return "; its pod did not start (" + s.Waiting + ")"
}

func (l *BackupLine) start(ctx context.Context, cur storepkg.LineWork) error {
	var storeID string
	if cur.Kind != storepkg.BackupWorkCheck {
		st, err := l.store.GetBackupStore(ctx)
		if err != nil {
			return err
		}
		storeID = st.StoreID
	}
	var err error
	switch cur.Kind {
	case storepkg.BackupWorkBackup:
		claims, err := kubevirt.BackupSourceClaims(cur.Backup)
		if err != nil {
			return err
		}
		storage := l.jobs.StoreStorage(ctx, claims[0])
		l.mu.Lock()
		l.keepStorage(storage)
		l.mu.Unlock()
		_, err = l.jobs.StartBackup(ctx, cur.Backup, l.reserve(storage), storeID)
	case storepkg.BackupWorkRestore:
		_, err = l.jobs.StartRestore(ctx, cur.Backup, cur.Volume, storeID)
	case storepkg.BackupWorkRestoreVM:
		_, err = l.jobs.StartVMRestore(ctx, cur.Backup, cur.VM, cur.Volumes, storeID)
	case storepkg.BackupWorkDelete:
		_, err = l.jobs.StartDelete(ctx, cur.Backup, storeID)
	case storepkg.BackupWorkCheck:
		_, err = l.jobs.StartCheck(ctx, cur.ID == storepkg.BackupCheckMark)
	default:
		err = fmt.Errorf("unknown work %q", cur.Kind)
	}
	return err
}

// reserve is the part of the store kept free: more on the disks' own storage, or when that is not known, as filling
// it would stop every VM.
func (l *BackupLine) reserve(storage string) int64 {
	switch {
	case l.reservePercent > 0:
		return l.reservePercent
	case storage == kubevirt.StoreOtherStorage:
		return 5
	default:
		return 20
	}
}

// end ends work whose pod is gone, as its outcome says.
func (l *BackupLine) end(ctx context.Context, cur storepkg.LineWork) error {
	switch cur.Kind {
	case storepkg.BackupWorkBackup:
		var disks []domain.BackupDisk
		failure := cur.Failure
		if failure == "" {
			var m struct {
				Disks []domain.BackupDisk `json:"disks"`
			}
			if err := json.Unmarshal([]byte(cur.Result), &m); err != nil || len(m.Disks) == 0 {
				failure = "the mover's result could not be read"
			} else if want := max(len(cur.Backup.Parts), 1); len(m.Disks) != want {
				failure = fmt.Sprintf("the mover copied %d disks of %d", len(m.Disks), want)
			}
			disks = m.Disks
		}
		return l.store.FinishBackup(ctx, cur.ID, disks, failure)
	case storepkg.BackupWorkDelete:
		if cur.Failure != "" {
			return l.store.FailBackupDelete(ctx, cur.ID, cur.Failure)
		}
		return l.store.FinishBackupDelete(ctx, cur.ID)
	case storepkg.BackupWorkRestore:
		if cur.Result == heldResult {
			return l.store.HoldRestore(ctx, cur.ID, cur.Failure)
		}
		// A restore cancelled after its outcome was kept is still cancelled: the row says so.
		wasCancelled := cur.Failure == cancelled || cur.Volume.RestoreState == domain.RestoreCancelling
		if err := l.store.FinishRestore(ctx, cur.ID, cur.Failure); err != nil {
			return err
		}
		if !wasCancelled {
			return nil
		}
		// What was cancelled goes, its disk with it; if that fails it stays, failed, for its owner to delete.
		return l.store.DeleteVolume(ctx, cur.Volume.ProjectID, cur.ID, func(v domain.Volume) error { return l.disks.DeleteVolume(ctx, v) })
	case storepkg.BackupWorkRestoreVM:
		// One cancelled stays, failed as cancelled, for its owner to delete with its volumes.
		if cur.Result == heldResult {
			return l.store.HoldVMRestore(ctx, cur.ID, namedDisks(cur.Failure, cur))
		}
		return l.store.FinishVMRestore(ctx, cur.ID, namedDisks(cur.Failure, cur))
	case storepkg.BackupWorkCheck:
		var c kubevirt.CheckResult
		failure := cur.Failure
		if failure == "" {
			if err := json.Unmarshal([]byte(cur.Result), &c); err != nil || c.StoreID == "" {
				failure = "the store's mark could not be read"
			}
		}
		if failure == "" && cur.ID == storepkg.BackupCheckMark {
			if _, err := l.store.AdoptStoreID(ctx, c.StoreID); err != nil {
				return err
			}
		}
		present := map[string]bool{}
		for _, p := range c.Present {
			present[p] = true
		}
		if err := l.store.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: c.StoreID, FreeBytes: c.FreeBytes, TotalBytes: c.TotalBytes,
			Present: present}, failure); err != nil {
			return err
		}
		return l.store.FinishCheck(ctx)
	}
	return fmt.Errorf("unknown work %q", cur.Kind)
}

// shownFailure is what a failure says to the project's members: how big the store is, and how full, is for admins, who
// see it on the store's card.
func shownFailure(message string) string {
	if strings.HasPrefix(message, mover.ErrNoRoom.Error()) {
		if message != mover.ErrNoRoom.Error() {
			log.Printf("backup line: %s", message)
		}
		return mover.ErrNoRoom.Error()
	}
	return message
}
