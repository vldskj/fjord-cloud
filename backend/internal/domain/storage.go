package domain

import "time"

// StorageUsageKept is how long it is kept how full the storage was: the longest range that is shown and a little more.
const StorageUsageKept = 7*24*time.Hour + time.Hour

const (
	// storageStale is when a usage is too old to go by. A storage driver may tell the same for ten minutes, and a
	// kubelet may take some more.
	storageStale = 15 * time.Minute
	// StorageAnswerGap is how far apart two rounds are at the most that come one after the other.
	StorageAnswerGap = vmUsageGap
	// storageMissed is how many times in a row the server must not answer: one can be missed on the way.
	storageMissed = 2

	storageLowPercent     = 80
	storageVeryLowPercent = 90
)

type StorageKind string

const (
	StorageNFS    StorageKind = "nfs"
	StorageOther  StorageKind = "other"  // whether it answers cannot be told
	StorageUnread StorageKind = "unread" // the cluster did not say
)

// Storage is somewhere volumes are made, which is a storage class of the cluster. Only what Fjord Cloud uses counts:
// where VMs' disks are made and where its own volumes are.
type Storage struct {
	Name    string      `json:"name"`
	Kind    StorageKind `json:"kind"`
	VMDisks bool        `json:"vmDisks"`
	System  bool        `json:"system"`
	// Claim is the volume of Fjord Cloud's own, as namespace/name, whose storage was never read. Such a storage has no
	// name, and may be one of the others.
	Claim string `json:"claim,omitempty"`

	// Only for admins, and empty when it has none.
	Driver string `json:"driver"`
	Server string `json:"server"`
	Path   string `json:"path"`
}

// StorageAnswer says whether the storage's server could be reached at a moment.
type StorageAnswer struct {
	At       time.Time
	Answered bool
}

// StorageSilence is the times in a row, up to the last one, that a server did not answer which had answered before.
type StorageSilence struct {
	Times       int
	First, Last time.Time
}

type StorageState string

const (
	StorageOK       StorageState = "ok"
	StorageLow      StorageState = "low"
	StorageVeryLow  StorageState = "veryLow"
	StorageNoAnswer StorageState = "noAnswer"
	StorageUnknown  StorageState = "unknown"
)

// StorageStateNow tells how the storage is, and since when when it does not answer. usage is the last there is, or nil.
func StorageStateNow(usage *StorageUsage, silence StorageSilence, now time.Time) (StorageState, *time.Time) {
	if silence.Times >= storageMissed && now.Sub(silence.Last) <= vmUsageGap {
		return StorageNoAnswer, &silence.First
	}
	if usage == nil || usage.TotalBytes <= 0 || now.Sub(usage.At) > storageStale {
		return StorageUnknown, nil
	}
	switch percent := float64(usage.UsedBytes) / float64(usage.TotalBytes) * 100; {
	case percent >= storageVeryLowPercent:
		return StorageVeryLow, nil
	case percent >= storageLowPercent:
		return StorageLow, nil
	}
	return StorageOK, nil
}

// StorageUsagePoint is the average over a step that begins At.
type StorageUsagePoint struct {
	At time.Time `json:"at"`
	// State is VMUsageOff while the storage did not answer.
	State     VMUsageState `json:"state"`
	UsedBytes *float64     `json:"usedBytes"`
}

// StorageUsagePoints is VMUsagePoints for the storage. A step in which it mostly did not answer has no value, although
// the driver goes on telling the last one for a while.
func StorageUsagePoints(usage []StorageUsage, answers []StorageAnswer, from, to time.Time, step time.Duration) []StorageUsagePoint {
	usedAt, askedAt := make([]time.Time, len(usage)), make([]time.Time, len(answers))
	for i, u := range usage {
		usedAt[i] = u.At
	}
	for i, a := range answers {
		askedAt[i] = a.At
	}
	used := usageSteps(usedAt, from, to, step, func(i int, _ time.Duration) (usageAverages, bool) {
		return usageAverages{asFloat(&usage[i].UsedBytes)}, false
	})
	asked := usageSteps(askedAt, from, to, step, func(i int, _ time.Duration) (usageAverages, bool) {
		return usageAverages{}, !answers[i-1].Answered && !answers[i].Answered
	})
	points := make([]StorageUsagePoint, len(used))
	for n := range used {
		points[n].At = from.Add(time.Duration(n) * step)
		if state := asked[n].into(step); state == VMUsageOff {
			points[n].State = state
			continue
		}
		points[n].State = used[n].into(step, &points[n].UsedBytes)
	}
	return points
}

// StorageAmounts is what was given out of the storage, by what it is for. It is what was asked for, not what is taken:
// how much of the storage a single disk takes cannot be told on a file server.
type StorageAmounts struct {
	RootDiskBytes int64 `json:"rootDiskBytes"` // of VMs and of Kubernetes workers, and the ISOs in VMs' drives
	VolumeBytes   int64 `json:"volumeBytes"`
	ImageBytes    int64 `json:"imageBytes"`
	SnapshotBytes int64 `json:"snapshotBytes"`
}

// Total is all of them together.
func (a StorageAmounts) Total() int64 {
	return a.RootDiskBytes + a.VolumeBytes + a.ImageBytes + a.SnapshotBytes
}

// ProjectStorage is what a project was given.
type ProjectStorage struct {
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
	StorageAmounts
}
