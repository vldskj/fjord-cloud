// Package cleanup holds back what the API deletes from the cluster of its own accord.
//
// The API brings the cluster to what the database says. With cleanup off it only logs what it would delete for that, so
// that a restored database can be compared with the cluster first. What a user asks to delete goes all the same, but a
// VM or a container that takes longer to go stays until cleanup is on.
package cleanup

import (
	"fmt"
	"log"
	"sync"
)

// Switch says whether cleanup runs. Nil means that it does.
type Switch struct {
	mu   sync.Mutex
	held map[string]bool
}

// Off returns a switch that holds everything back.
func Off() *Switch { return &Switch{held: map[string]bool{}} }

// IsOff says whether cleanup is held back.
func (s *Switch) IsOff() bool { return s != nil }

// Holds says that what is described must not be deleted now, and logs it the first time.
func (s *Switch) Holds(format string, args ...any) bool {
	if s == nil {
		return false
	}
	what := fmt.Sprintf(format, args...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held[what] {
		s.held[what] = true
		log.Printf("cleanup is off, would delete: %s", what)
	}
	return true
}

// Held is how many things were held back so far.
func (s *Switch) Held() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held)
}
