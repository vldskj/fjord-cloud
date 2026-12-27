package httpapi

import (
	"testing"
	"time"
)

// patience is how long tests wait for what must happen. It only takes that long when it does not.
const patience = 20 * time.Second

// waitFor waits until something is so.
func waitFor(t *testing.T, what string, so func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !so(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain: %s", what)
		}
	}
}

// holds says whether somebody holds a lock.
func (v *vpcLocks) holds(name lockName) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	l := v.locks[name]
	return l != nil && len(l.sem) == 1
}
