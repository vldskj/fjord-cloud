package httpapi

import (
	"bytes"
	"log"
	"os"
	"sync"
	"testing"
)

// logBuffer keeps what is logged. It may be read while the clean-up an earlier test left running still logs.
type logBuffer struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.out.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.out.String()
}

func (b *logBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.out.Reset()
}

// collectLog keeps what is logged until the test ends.
func collectLog(t *testing.T) *logBuffer {
	t.Helper()
	logged := &logBuffer{}
	log.SetOutput(logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return logged
}
