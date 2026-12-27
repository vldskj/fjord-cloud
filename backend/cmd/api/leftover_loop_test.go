package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

// A round that panics counts as failed, and the next comes at its time.
func TestLeftoverFloatingIPsOutliveAPanic(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	readonly.Enable("leftover floating ips")
	defer readonly.Disable()
	const every = 50 * time.Millisecond
	for _, broken := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(t.Context(), 4*every+every/2)
		rounds := 0
		deleteLeftoverFloatingIPs(ctx, func(context.Context) error {
			if rounds++; broken {
				panic("broken list")
			}
			return nil
		}, every)
		cancel()
		if rounds < 2 || rounds > 5 {
			t.Errorf("broken %v: %d rounds in the time of 4", broken, rounds)
		}
		out.Reset()
		readonly.Summarize()
		if complete := strings.Contains(out.String(), "the list is complete"); complete == broken {
			t.Errorf("broken %v: %s", broken, &out)
		}
	}
}
