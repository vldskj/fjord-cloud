// Package testdb gives tests the database they use. Only tests import it.
package testdb

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const envName = "FJORD_STORE_TEST_DATABASE_URL"

// clockSlack is how far the database's clock may be from this machine's: tests that compare times it wrote with
// times taken here fail falsely beyond it.
const clockSlack = 5 * time.Second

var (
	clockOnce sync.Once
	clockErr  error
)

// URL is the address of the database tests use, from FJORD_STORE_TEST_DATABASE_URL; a test without one is skipped.
// Once in each test binary, it sees that the database's clock is this machine's, and fails the test, saying how far
// off it is, when it is not.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(envName)
	if url == "" {
		t.Skip(envName + " is required")
	}
	clockOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		clockErr = clockError(ctx, url, time.Now)
	})
	if clockErr != nil {
		t.Fatal(clockErr)
	}
	return url
}

// clockError says how far the database's now() is from this machine's clock, as now tells it, when that is more than
// clockSlack.
func clockError(ctx context.Context, url string, now func() time.Time) error {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf("connect to the test database: %w", err)
	}
	defer conn.Close(ctx)
	before := now()
	var theirs time.Time
	if err := conn.QueryRow(ctx, `SELECT now()`).Scan(&theirs); err != nil {
		return fmt.Errorf("read the test database's clock: %w", err)
	}
	after := now()
	ours := before.Add(after.Sub(before) / 2)
	if off := theirs.Sub(ours); off > clockSlack || off < -clockSlack {
		return fmt.Errorf("the test database's clock is %s off this machine's (%s there, %s here): tests that compare "+
			"its times with this machine's would fail falsely; set the clock of the machine the database runs on",
			off.Round(time.Second), theirs.UTC().Format(time.TimeOnly), ours.UTC().Format(time.TimeOnly))
	}
	return nil
}
