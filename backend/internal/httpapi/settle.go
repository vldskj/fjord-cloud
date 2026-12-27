package httpapi

import (
	"context"
	"sync"
	"time"
)

// settleWait is how long a look waits for all that it settles.
var settleWait = time.Second

// settling holds the settlements that go on, by what they settle.
var settling sync.Map // settlingKey to *settlement

type settlingKey struct {
	locks *vpcLocks
	// name is that of the volume's or VM's lock.
	name string
}

type settlement struct {
	done    chan struct{}
	changed bool // once done
}

// settle ends what a look found unfinished, and says whether that changed the volume or VM by the time wait ends. The
// look does not wait longer, but what was begun goes on for changeTimeout: ended with the look, it could stop between
// the cluster and the database each time. Whatever is left then is found by the next look. Looks that come meanwhile
// share it instead of queueing up behind its lock.
func settle(wait context.Context, locks *vpcLocks, name string, change func(ctx context.Context) bool) bool {
	key := settlingKey{locks, name}
	mine := &settlement{done: make(chan struct{})}
	found, shared := settling.LoadOrStore(key, mine)
	if !shared {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(wait), changeTimeout)
			defer cancel()
			mine.changed = change(ctx)
			settling.Delete(key)
			close(mine.done)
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
