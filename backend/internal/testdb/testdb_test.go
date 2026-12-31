package testdb

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// A database whose clock is not this machine's is told, and how far off it is; one whose clock is, is not.
func TestClockError(t *testing.T) {
	url := os.Getenv(envName)
	if url == "" {
		t.Skip(envName + " is required")
	}
	ctx := context.Background()
	if err := clockError(ctx, url, time.Now); err != nil {
		t.Fatalf("the clocks agree: %v", err)
	}
	ahead := func() time.Time { return time.Now().Add(6 * time.Hour) }
	if err := clockError(ctx, url, ahead); err == nil || !strings.Contains(err.Error(), "6h0m") {
		t.Fatalf("six hours off: %v", err)
	}
}
