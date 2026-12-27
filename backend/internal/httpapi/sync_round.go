package httpapi

import (
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
)

// syncParallel is how many VPCs a sync loop works on at a time, so that one that is stuck does not hold up the rest.
const syncParallel = 4

// What failed syncFailuresInARow times in a row is tried again after syncPause, then twice that, up to syncPauseMax.
const (
	syncFailuresInARow = 3
	syncPause          = 10 * time.Second
	syncPauseMax       = time.Minute
)

// syncRetries remembers from round to round what fails, by what it is about. Its zero value remembers nothing.
type syncRetries struct {
	failed map[string]syncFailure
}

type syncFailure struct {
	err     error
	inARow  int
	retryAt time.Time
}

// syncRound collects the failures of one round of a loop, also from several goroutines.
type syncRound struct {
	retries  *syncRetries
	now      time.Time
	mu       sync.Mutex
	failures map[string]error
	paused   map[string]bool
}

func (r *syncRetries) begin(now time.Time) *syncRound {
	return &syncRound{retries: r, now: now, failures: map[string]error{}, paused: map[string]bool{}}
}

// fail notes a failure of what.
func (r *syncRound) fail(what string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures[what] = err
}

// try runs do, unless it has failed too often to be tried again already. It returns the failure, in that case the
// last one. A panic is a failure like any other.
func (r *syncRound) try(what string, do func() error) error {
	if last := r.retries.failed[what]; r.now.Before(last.retryAt) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.failures[what], r.paused[what] = last.err, true
		return last.err
	}
	err := crash.Call(what, do)
	if err != nil {
		r.fail(what, err)
	}
	return err
}

// guard runs do for one item and notes a panic as a failure of what, so that it does not hold up the other items.
func (r *syncRound) guard(what string, do func()) {
	if err := crash.Call(what, func() error { do(); return nil }); err != nil {
		r.fail(what, err)
	}
}

// end returns the round's failures, what is paused included, and remembers them for the next round.
func (r *syncRound) end() map[string]error {
	failed := map[string]syncFailure{}
	for what, err := range r.failures {
		last := r.retries.failed[what]
		if !r.paused[what] {
			last = syncFailure{err: err, inARow: last.inARow + 1}
			if times := last.inARow - syncFailuresInARow; times >= 0 {
				last.retryAt = r.now.Add(min(syncPause<<min(times, 10), syncPauseMax))
			}
		}
		failed[what] = last
	}
	r.retries.failed = failed
	return r.failures
}

// inGroups runs do for every item and returns when all are done: those of a group one after the other, and
// syncParallel groups at a time.
func inGroups[T any](items []T, group func(T) string, do func(T)) {
	groups := map[string][]T{}
	var order []string
	for _, item := range items {
		g := group(item)
		if groups[g] == nil {
			order = append(order, g)
		}
		groups[g] = append(groups[g], item)
	}
	var wg crash.Group
	free := make(chan struct{}, syncParallel)
	for _, g := range order {
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			for _, item := range groups[g] {
				do(item)
			}
		})
	}
	wg.Wait()
}
