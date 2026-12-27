package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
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
	done    chan struct{}
	changed bool // once done
}

// settle ends what a look found unfinished, and says whether that changed the volume or VM by the time wait ends. The
// look does not wait longer, but what was begun goes on for changeTimeout: ended with the look, it could stop between
// the cluster and the database each time. Whatever is left then is found by the next look. Looks that come meanwhile
// share it instead of queueing up behind its lock.
func settle(wait context.Context, locks *vpcLocks, name lockName, change func(ctx context.Context) bool) bool {
	key := settlingKey{locks, name}
	mine := &settlement{done: make(chan struct{})}
	found, shared := settling.LoadOrStore(key, mine)
	if !shared {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(wait), changeTimeout)
			defer cancel()
			defer func() {
				// This is outside the request, whose panics net/http catches: here one would end the API.
				if p := recover(); p != nil {
					log.Printf("settle %v: panic: %v\n%s", name, p, debug.Stack())
				}
				settling.Delete(key)
				close(mine.done)
			}()
			mine.changed = change(ctx)
		}()
	}
	s := found.(*settlement)
	select {
	case <-s.done:
		return s.changed
	case <-wait.Done():
		return false
	}
}

// LookAndSettle runs look and waits for all that it began to settle, as a look itself does not wait for long. It fails
// when look does, a panic included, and when something still goes on as ctx ends.
func LookAndSettle(ctx context.Context, look func() error) error {
	err := crash.Call("look at everything", look)
	return errors.Join(err, WaitSettled(ctx))
}

// WaitSettled waits for what looks have begun to settle until now, and fails when some of it still goes on as ctx ends.
func WaitSettled(ctx context.Context) error {
	begun := map[lockName]<-chan struct{}{}
	settling.Range(func(key, s any) bool {
		begun[key.(settlingKey).name] = s.(*settlement).done
		return true
	})
	for name, done := range begun {
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("still settling %v: %w", name, ctx.Err())
		}
	}
	return nil
}
