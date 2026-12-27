package domain

import (
	"slices"
	"time"
)

const (
	KubernetesWorkerCreating = "Creating"
	KubernetesWorkerReady    = "Ready"
	KubernetesWorkerNotReady = "NotReady"
	KubernetesWorkerDeleting = "Deleting"

	// KubernetesWorkerNoCapacity is why a worker is still being made: no host has room for its VM.
	KubernetesWorkerNoCapacity = "NO_CAPACITY"
	// KubernetesWorkerAlone is why a broken worker is not replaced: there is no other that is fine.
	KubernetesWorkerAlone = "ALONE"
)

// Why no worker is made.
const (
	KubernetesWaitImage       = "IMAGE"
	KubernetesWaitImageFailed = "IMAGE_FAILED"
)

// How full a cluster's storage is. A full one takes no changes but deletions.
const (
	KubernetesStorageHigh = "HIGH"
	KubernetesStorageFull = "FULL"
)

// How the number of workers can change now.
const (
	KubernetesCountAny   = "any"
	KubernetesCountFewer = "fewer"
	KubernetesCountNone  = "none"
)

const (
	// KubernetesJoinTimeout is how long a new worker has to join, and how long its token is good for. One that has
	// not joined by then is replaced.
	KubernetesJoinTimeout = 30 * time.Minute
	// KubernetesDrainTimeout is how long pods get to leave a worker that goes.
	KubernetesDrainTimeout = 5 * time.Minute
	// KubernetesLeaveTimeout is how long what comes next waits for a worker that goes. The VM of one on a dead host may
	// not go for days.
	KubernetesLeaveTimeout = 2 * KubernetesDrainTimeout
	// kubernetesAwayTimeout is how long a worker that is to be replaced must have been not ready to go before the new one
	// is there. For a moment any worker may be so.
	kubernetesAwayTimeout = time.Minute
	// KubernetesRepairTimeout is how long a worker may be not ready before another takes its place, and how long
	// another must have been ready by then.
	KubernetesRepairTimeout = 10 * time.Minute

	// kubernetesUpgradeStuck is how long an upgrade may go without a new worker that is ready before it counts as
	// stuck. It is counted from when the last one was made, so that one had its time to join and an old one its time
	// to leave, and the next one had the same.
	kubernetesUpgradeStuck = 2 * (KubernetesJoinTimeout + KubernetesDrainTimeout)

	// kubernetesWorkerRoom is how many workers a cluster may have for a while, also when fewer are wanted.
	kubernetesWorkerRoom = 10
)

// KubernetesWorker is a VM that runs a cluster's pods. Its ID is also the name of its node.
type KubernetesWorker struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	Status    string    `json:"status"`
	Reason    string    `json:"reason"` // why it is still in status Creating or not replaced, when that is known
	CreatedAt time.Time `json:"createdAt"`

	// Replacing says that someone asked for another in its place, which has not come yet or is only just there.
	Replacing bool `json:"replacing"`

	// Joined says that its node has been in the cluster, Ready that it was fine when last seen.
	Joined bool `json:"-"`
	Ready  bool `json:"-"`
	// ReadySince and NotReadySince say since when it has been seen so without a gap. Only the loop knows, and it does
	// not take time in which it could not look for either. Zero for one that is not so, or not known to be.
	ReadySince    time.Time `json:"-"`
	NotReadySince time.Time `json:"-"`
	// DeletingAt is when it was asked to go; zero for one that stays.
	DeletingAt time.Time `json:"-"`
}

// SetStatus works out the status from what the database knows.
func (w *KubernetesWorker) SetStatus() {
	switch {
	case !w.DeletingAt.IsZero():
		w.Status = KubernetesWorkerDeleting
	case !w.Joined:
		w.Status = KubernetesWorkerCreating
	case w.Ready:
		w.Status = KubernetesWorkerReady
	default:
		w.Status = KubernetesWorkerNotReady
	}
}

// healthy says whether a worker runs pods, as far as is known.
func (w KubernetesWorker) healthy() bool { return w.Joined && w.Ready }

// Broken says whether a worker has been not ready for so long that it is not expected back.
func (w KubernetesWorker) Broken(now time.Time) bool {
	return w.Joined && !w.Ready && !w.NotReadySince.IsZero() && now.Sub(w.NotReadySince) > KubernetesRepairTimeout
}

// away says whether a worker has been not ready for longer than a moment.
func (w KubernetesWorker) away(now time.Time) bool {
	return w.Joined && !w.Ready && !w.NotReadySince.IsZero() && now.Sub(w.NotReadySince) > kubernetesAwayTimeout
}

// steady says whether a worker has been fine for long enough to tell that others which are not are broken, and not
// just on their way back after something kept all of them away.
func (w KubernetesWorker) steady(now time.Time) bool {
	return w.healthy() && !w.ReadySince.IsZero() && now.Sub(w.ReadySince) > KubernetesRepairTimeout
}

// outdated says whether another worker is to take the place of w: one of the cluster's version, or one that was asked for.
func (c *KubernetesCluster) outdated(w KubernetesWorker) bool {
	return w.Version != c.Version || w.Replacing
}

// AddressesToCome says how many more addresses the cluster's workers will take in its subnet, also the one that an
// upgrade or a replacement adds for a while. A worker has its address only some time after its record, and one that goes keeps its own
// while another comes in its place.
func (c *KubernetesCluster) AddressesToCome(hasAddress func(worker string) bool) int {
	want, have := c.WorkerCount, 0
	if want > 0 && slices.ContainsFunc(c.Workers, func(w KubernetesWorker) bool { return w.DeletingAt.IsZero() && c.outdated(w) }) {
		want++
	}
	for _, w := range c.Workers {
		if w.DeletingAt.IsZero() && hasAddress(w.ID) {
			have++
		}
	}
	return max(0, want-have)
}

// PlanKubernetesWorkers says how many workers to add and which ones to remove next. An upgrade adds one worker of the
// new version, waits until it is ready, and only then removes an old one, so a version that does not work stops there
// with the old workers in place. A worker that is to be replaced goes the same way, unless it is not ready for
// longer than a moment: then there is nothing to wait for.
func PlanKubernetesWorkers(c KubernetesCluster, now time.Time) (add int, remove []string) {
	var stay []KubernetesWorker
	leaving := false
	for _, w := range c.Workers {
		switch {
		case !w.DeletingAt.IsZero():
			leaving = leaving || now.Sub(w.DeletingAt) < KubernetesLeaveTimeout
		case !w.Joined && now.Sub(w.CreatedAt) > KubernetesJoinTimeout:
			remove = append(remove, w.ID)
		default:
			stay = append(stay, w)
		}
	}
	// One that broke is replaced, one at a time, and only while another is fine: when all are lost the way to the
	// API is the likelier reason, and new workers would not help.
	if !leaving && len(remove) == 0 && slices.ContainsFunc(stay, func(w KubernetesWorker) bool { return w.steady(now) }) {
		if i := slices.IndexFunc(stay, func(w KubernetesWorker) bool { return w.Broken(now) }); i >= 0 {
			remove = append(remove, stay[i].ID)
			stay = slices.Delete(stay, i, i+1)
		}
	}

	// The new worker an upgrade waits for.
	isPending := func(w KubernetesWorker) bool { return !c.outdated(w) && !w.healthy() }
	// Someone who asks for it knows better than the above whether a new one helps, also when no other is fine. The next
	// one waits until the new one is ready, or broke as well.
	if !leaving && len(remove) == 0 && !slices.ContainsFunc(stay, func(w KubernetesWorker) bool { return isPending(w) && !w.Broken(now) }) {
		if i := slices.IndexFunc(stay, func(w KubernetesWorker) bool { return w.Replacing && w.away(now) }); i >= 0 {
			remove = append(remove, stay[i].ID)
			stay = slices.Delete(stay, i, i+1)
		}
	}
	hasOld := slices.ContainsFunc(stay, c.outdated)
	pending := slices.IndexFunc(stay, isPending)
	excess := len(stay) - c.WorkerCount
	if excess <= 0 {
		add = -excess
		if excess == 0 && hasOld && pending < 0 && !leaving && len(remove) == 0 {
			add = 1
		}
		// Those that go still take their room, so that replacing workers whose VMs cannot go does not end in ever more
		// VMs. But some that are stuck must not keep the cluster short: there may be half as many again.
		room := max(c.WorkerCount+c.WorkerCount/2, kubernetesWorkerRoom) + 1
		return max(0, min(add, room-len(c.Workers), MaxKubernetesWorkers+1-len(c.Workers))), remove
	}
	if hasOld && pending >= 0 {
		stay = slices.Delete(stay, pending, pending+1)
		excess--
	}
	// The least useful first: not ready, then of the old version or to be replaced, then the newest.
	slices.SortStableFunc(stay, func(a, b KubernetesWorker) int {
		rank := func(w KubernetesWorker) int {
			r := 0
			if w.healthy() {
				r += 2
			}
			if !c.outdated(w) {
				r++
			}
			return r
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	for _, w := range stay[:excess] {
		remove = append(remove, w.ID)
	}
	return 0, remove
}
