package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
)

// settleWait is how long a look waits for all that it settles.
var settleWait = time.Second

// settling holds the settlements that go on, by what they settle.
var settling sync.Map // settlingKey to *settlement

type settlingKey struct {
	locks *vpcLocks
	// name is that of the volume's or VM's lock.
	name lockName
}

type settlement struct {
	done chan struct{}
	// Once done:
	changed bool
	err     error // what is left for the next look
}

// settle ends what a look found unfinished, and says whether that changed the volume or VM by the time wait ends. The
// look does not wait longer, but what was begun goes on for changeTimeout: ended with the look, it could stop between
// the cluster and the database each time. Whatever is left then is found by the next look. Looks that come meanwhile
// share it instead of queueing up behind its lock.
func settle(wait context.Context, locks *vpcLocks, name lockName, change func(ctx context.Context) (bool, error)) bool {
	key := settlingKey{locks, name}
	mine := &settlement{done: make(chan struct{})}
	found, shared := settling.LoadOrStore(key, mine)
	if !shared {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(wait), changeTimeout)
			defer cancel()
			defer func() {
				if mine.err != nil {
					log.Printf("settle %v: %v", name, mine.err)
				}
				settling.Delete(key)
				close(mine.done)
			}()
			// This is outside the request, whose panics net/http catches: here one would end the API.
			defer crash.Into(&mine.err, fmt.Sprintf("settle %v", name))
			mine.changed, mine.err = change(ctx)
		}()
	}
	s := found.(*settlement)
	fullLookOf(wait).settles(name, s)
	select {
	case <-s.done:
		return s.changed
	case <-wait.Done():
		return false
	}
}

// fullLook gathers what the looks of one LookAndSettle do not tell in their answers.
type fullLook struct {
	mu      sync.Mutex
	settled map[*settlement]lockName
	unread  []error
}

type fullLookKey struct{}

// fullLookOf is nil for a look of its own, and then nothing is gathered.
func fullLookOf(ctx context.Context) *fullLook {
	l, _ := ctx.Value(fullLookKey{}).(*fullLook)
	return l
}

func (l *fullLook) settles(name lockName, s *settlement) {
	if l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.settled[s] = name
	}
}

// goesOn adds what is being settled now, also for others: they may have moved a volume already, and then the looks of
// this one find nothing to settle on it.
func (l *fullLook) goesOn() {
	settling.Range(func(key, s any) bool {
		l.settles(key.(settlingKey).name, s.(*settlement))
		return true
	})
}

// couldNotRead is for a state without which a look does not know what there is to settle.
func (l *fullLook) couldNotRead(err error) {
	if l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.unread = append(l.unread, err)
	}
}

// LookAndSettle runs look, whose looks take its ctx, and waits for all that is settled meanwhile, as a look itself does
// not wait for long. It fails when look does, a panic included, when a look could not read what there is to settle, and when
// something was not settled or still goes on as ctx ends.
func LookAndSettle(ctx context.Context, look func(ctx context.Context) error) error {
	all := &fullLook{settled: map[*settlement]lockName{}}
	all.goesOn()
	errs := []error{crash.Call("look at everything", func() error { return look(context.WithValue(ctx, fullLookKey{}, all)) })}
	all.goesOn()
	all.mu.Lock()
	defer all.mu.Unlock()
	errs = append(errs, all.unread...)
	for s, name := range all.settled {
		select {
		case <-s.done:
			errs = append(errs, s.err)
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("still settling %v: %w", name, ctx.Err()))
		}
	}
	return errors.Join(errs...)
}
