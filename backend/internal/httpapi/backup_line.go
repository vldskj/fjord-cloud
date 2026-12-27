package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// BackupLineStore is what the backup line keeps in the database.
type BackupLineStore interface {
	CurrentBackupWork(ctx context.Context) (storepkg.LineWork, error)
	NextBackupWork(ctx context.Context) (domain.BackupWork, bool, error)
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
	FinishCheck(ctx context.Context) error
	GetBackupStore(ctx context.Context) (domain.BackupStoreState, error)
	AdoptStoreID(ctx context.Context, id string) (string, error)
	RecordStoreCheck(ctx context.Context, c storepkg.StoreCheck, why string) error
	DeleteVolume(ctx context.Context, projectID string, id string, clusterDelete func(domain.Volume) error) error
}

// MoverJobs starts and reads the mover's Jobs in the cluster.
type MoverJobs interface {
	StartBackup(ctx context.Context, b domain.Backup, reservePercent int64) (string, error)
	StartRestore(ctx context.Context, b domain.Backup, v domain.Volume) (string, error)
	StartDelete(ctx context.Context, b domain.Backup) (string, error)
	StartCheck(ctx context.Context, mark bool) (string, error)
	State(ctx context.Context, name string) (kubevirt.MoverState, error)
	Remove(ctx context.Context, name string) (bool, error)
	StoreStorage(ctx context.Context, diskClaim string) string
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
)

// BackupLineStatus is what the console tells of the line.
type BackupLineStatus struct {
	// Storage says whether the store is on the disks' storage, as last seen when a backup started.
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

	mu     sync.Mutex
	status BackupLineStatus
}

func NewBackupLine(store BackupLineStore, jobs MoverJobs, volumes VolumeStateReader, disks volumeDeleter, reservePercent int64) *BackupLine {
	return &BackupLine{store: store, jobs: jobs, volumes: volumes, disks: disks, reservePercent: reservePercent,
		status: BackupLineStatus{Storage: kubevirt.StoreStorageUnknown}}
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
		err := l.round(ctx)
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
	cur, err := l.store.CurrentBackupWork(ctx)
	if err != nil {
		return err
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
	w, ok, err := l.store.NextBackupWork(ctx)
	if err != nil || !ok {
		return false, err
	}
	var notReady string
	switch w.Kind {
	case storepkg.BackupWorkRestore, storepkg.BackupWorkBackup:
		v := w.Volume
		if w.Kind == storepkg.BackupWorkBackup {
			v = domain.Volume{ID: w.Backup.SourceID, ProjectID: w.Backup.ProjectID, DiskGeneration: w.Backup.SourceDiskGeneration}
		}
		states, err := l.volumes.VolumeStates(ctx, []domain.Volume{v})
		if err != nil {
			return false, err
		}
		state, ok := states[v.ID]
		if !ok {
			state = kubevirt.VolumeState{Status: kubevirt.VolumeMissing}
		}
		if state.Status != kubevirt.VolumeAvailable {
			notReady = fmt.Sprintf("the volume's disk is %s", state.Status)
			if state.Message != "" {
				notReady += ": " + state.Message
			}
		}
		if w.Kind == storepkg.BackupWorkRestore && notReady != "" {
			// A blank disk being made is waited for; one that failed fails the volume.
			if state.Status == kubevirt.VolumeFailed || state.Status == kubevirt.VolumeMissing {
				return false, l.store.FailQueuedRestore(ctx, w.Volume.ID, notReady)
			}
			return false, nil
		}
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
	gone, err := l.jobs.Remove(ctx, name)
	if err != nil {
		return err
	}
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
		return nil
	}
	return l.end(ctx, cur)
}

// watch starts the work's Job when it has none, and reads it otherwise. ended says how it ended is known.
func (l *BackupLine) watch(ctx context.Context, cur storepkg.LineWork) (failure, result string, ended bool, err error) {
	if (cur.Kind == storepkg.BackupWorkBackup && cur.Backup.Status == domain.BackupCancelling) ||
		(cur.Kind == storepkg.BackupWorkRestore && cur.Volume.RestoreState == domain.RestoreCancelling) {
		return cancelled, "", true, nil
	}
	stalled := cur.ProgressAge >= backupStallAfter
	if !cur.Started {
		if stalled {
			return "the mover's Job could not be made for " + backupStallAfter.String(), "", true, nil
		}
		if err := l.start(ctx, cur); err != nil {
			return "", "", false, err
		}
		return "", "", false, l.store.MarkWorkStarted(ctx, cur.ID)
	}
	s, err := l.jobs.State(ctx, kubevirt.MoverJobName(cur.Kind, cur.ID))
	if err != nil {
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
		return s.Message, "", true, nil
	}
	if s.Progress > cur.Progress {
		return "", "", false, l.store.RecordWorkProgress(ctx, cur.ID, s.Progress)
	}
	if stalled {
		return fmt.Sprintf("no progress for %s", backupStallAfter), "", true, nil
	}
	return "", "", false, nil
}

func (l *BackupLine) start(ctx context.Context, cur storepkg.LineWork) error {
	var err error
	switch cur.Kind {
	case storepkg.BackupWorkBackup:
		storage := l.jobs.StoreStorage(ctx, kubevirt.VolumeClaimName(cur.Backup.SourceID, cur.Backup.SourceDiskGeneration))
		l.mu.Lock()
		l.status.Storage = storage
		l.mu.Unlock()
		_, err = l.jobs.StartBackup(ctx, cur.Backup, l.reserve(storage))
	case storepkg.BackupWorkRestore:
		_, err = l.jobs.StartRestore(ctx, cur.Backup, cur.Volume)
	case storepkg.BackupWorkDelete:
		_, err = l.jobs.StartDelete(ctx, cur.Backup)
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
		if err := l.store.FinishRestore(ctx, cur.ID, cur.Failure); err != nil {
			return err
		}
		if cur.Failure != cancelled {
			return nil
		}
		// What was cancelled goes, its disk with it; if that fails it stays, failed, for its owner to delete.
		return l.store.DeleteVolume(ctx, cur.Volume.ProjectID, cur.ID, func(v domain.Volume) error { return l.disks.DeleteVolume(ctx, v) })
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
