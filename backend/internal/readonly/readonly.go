// Package readonly keeps the API from changing the cluster while a restored database is looked at.
//
// The API brings the cluster to what the database says. A database from a backup does not know what was made or changed
// since, and an API that starts with it would take all of that away. In read-only mode every request that would change
// a cluster stops at the client (Wrap), and the API works on a copy of the database (store.CopyForLooking). The loops
// run as always otherwise, so what they try to do is the list of what they will do once the mode is off.
//
// The mode is the process's: a client or loop that did not know of it would be a hole.
package readonly

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
)

type mode struct {
	mu      sync.Mutex
	noted   map[string]bool
	count   map[string]int       // of noted, by verb
	objects map[string]pretended // what the cluster would have by now, by path
	loops   map[string][]string  // what the last round of each loop failed at; nil before its first
	summary string
}

var (
	currentMu sync.RWMutex
	current   *mode
)

// Enable turns the mode on for the whole process. It comes before anything makes a client. loops are those that must
// have looked at everything before the list counts as complete.
func Enable(loops ...string) {
	m := &mode{noted: map[string]bool{}, count: map[string]int{}, objects: map[string]pretended{}, loops: map[string][]string{}}
	for _, loop := range loops {
		m.loops[loop] = nil
	}
	currentMu.Lock()
	defer currentMu.Unlock()
	current = m
}

func active() *mode {
	currentMu.RLock()
	defer currentMu.RUnlock()
	return current
}

// On says whether the mode is on.
func On() bool { return active() != nil }

// note logs what would have been done, once.
func (m *mode) note(verb, format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	what := verb + " " + fmt.Sprintf(format, args...)
	if m.noted[what] {
		return
	}
	m.noted[what] = true
	m.count[verb]++
	log.Printf("read only: would %s", what)
}

// Round says how a round of a loop ended: err joins what it failed at, nil for nothing.
func Round(loop string, err error) {
	m := active()
	if m == nil {
		return
	}
	failures := []string{}
	for _, err := range parts(err) {
		failures = append(failures, err.Error())
	}
	slices.Sort(failures)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loops[loop] = failures
}

// Failures is Round for a loop that keeps its failures by what they are about.
func Failures(loop string, failures map[string]error) {
	if !On() {
		return
	}
	var errs []error
	for _, what := range slices.Sorted(maps.Keys(failures)) {
		for _, err := range parts(failures[what]) {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	Round(loop, errors.Join(errs...))
}

func parts(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var all []error
		for _, err := range joined.Unwrap() {
			all = append(all, parts(err)...)
		}
		return all
	}
	return []error{err}
}

// Summarize logs how much would be done, or what keeps the list from being complete, when that is not what it said last.
func Summarize() {
	m := active()
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var missing []string
	for _, loop := range slices.Sorted(maps.Keys(m.loops)) {
		switch failures := m.loops[loop]; {
		case failures == nil:
			missing = append(missing, loop+" has not looked yet")
		case len(failures) > 0:
			missing = append(missing, loop+": "+strings.Join(failures, "; "))
		}
	}
	summary := fmt.Sprintf("the list is complete: would create %d, change %d, delete %d, call %d",
		m.count["create"], m.count["change"], m.count["delete"], m.count["call"])
	if m.count["create"]+m.count["change"] > 0 {
		summary += "; what waits for something new to start is not in it"
	}
	if len(missing) > 0 {
		summary = "the list is NOT complete: " + strings.Join(missing, " | ")
	}
	if summary != m.summary {
		m.summary = summary
		log.Printf("read only: %s", summary)
	}
}
