// Package crash keeps a panic outside a request from ending the API. net/http catches those of a handler, but only in
// the goroutine it runs in; in any other goroutine a panic ends the process, and with it everybody's requests.
//
// It is not for what the API cannot go on without: preparing the database, holding the lead, listening.
package crash

import (
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"
)

// Error is a panic as a failure.
type Error struct {
	What  string
	Value any
}

func (e *Error) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Into, deferred, makes a panic the error a function returns. Defer it before anything else, so that locks and
// connections have been let go by then.
func Into(err *error, what string) {
	if value := recover(); value != nil {
		*err = caught(what, value, debug.Stack())
	}
}

// Log, deferred, ends a goroutine's panic with a line in the log. Defer it before anything else.
func Log(what string) {
	if value := recover(); value != nil {
		log.Printf("%s: %v", what, caught(what, value, debug.Stack()))
	}
}

// Call runs f and returns its error, or its panic as one.
func Call(what string, f func() error) (err error) {
	defer Into(&err, what)
	return f()
}

// stackEvery is how often the stack of the same panic is logged: a loop may meet it every few seconds.
const stackEvery = 10 * time.Minute

var (
	stacksMu sync.Mutex
	stacks   = map[string]time.Time{} // when each was last logged
)

func caught(what string, value any, stack []byte) *Error {
	err := &Error{What: what, Value: value}
	key, now := what+": "+err.Error(), time.Now()
	stacksMu.Lock()
	defer stacksMu.Unlock()
	for old, at := range stacks {
		if now.Sub(at) >= stackEvery {
			delete(stacks, old)
		}
	}
	if _, told := stacks[key]; !told {
		stacks[key] = now
		log.Printf("%s\n%s", key, stack)
	}
	return err
}

// Group is a sync.WaitGroup for what a request does at the same time. A panic in one of its goroutines goes on in Wait,
// in the request's own goroutine, where net/http catches it like any other of the request.
type Group struct {
	wg    sync.WaitGroup
	once  sync.Once
	value any
}

// Go runs f in a goroutine.
func (g *Group) Go(f func()) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer func() {
			if value := recover(); value != nil {
				g.once.Do(func() { g.value = fmt.Sprintf("%v\n%s", value, debug.Stack()) })
			}
		}()
		f()
	}()
}

// Wait waits for all of them.
func (g *Group) Wait() {
	g.wg.Wait()
	if g.value != nil {
		panic(g.value)
	}
}
