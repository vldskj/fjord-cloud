package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// One API at a time changes things: a second waits for the first to let go, and one whose database connection is
// cut learns that it no longer leads.
func TestLeadIsHeldByOneAtATime(t *testing.T) {
	first, _ := openStoreTestDB(t)
	second, _ := openStoreTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lead, err := first.Lead(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// A node that dies without closing the connection must not keep the lock for the hours of default keepalives.
	var idle string
	lead.mu.Lock()
	err = lead.conn.QueryRow(ctx, `SHOW tcp_keepalives_idle`).Scan(&idle)
	lead.mu.Unlock()
	if err != nil || idle != "10" {
		t.Fatalf("keepalive idle %q %v", idle, err)
	}
	// With data on its way to a dead node, retransmission decides, not keepalives: minutes without this.
	var userTimeout string
	lead.mu.Lock()
	err = lead.conn.QueryRow(ctx, `SHOW tcp_user_timeout`).Scan(&userTimeout)
	lead.mu.Unlock()
	// Postgres takes it only where the system has TCP_USER_TIMEOUT, as Linux has; elsewhere, as on macOS, it shows 0.
	var version string
	if err := first.pool.QueryRow(ctx, `SELECT version()`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if linux := strings.Contains(version, "linux"); err != nil || linux && userTimeout != "25000" {
		t.Fatalf("tcp_user_timeout %q %v on %s", userTimeout, err, version)
	} else if !linux {
		t.Logf("tcp_user_timeout not checked: the server is not on Linux (%s)", version)
	}
	got := make(chan *Leadership, 1)
	go func() {
		l, err := second.Lead(ctx, 50*time.Millisecond)
		if err != nil {
			t.Error(err)
		}
		got <- l
	}()
	select {
	case <-got:
		t.Fatal("a second API led while the first did")
	case <-time.After(500 * time.Millisecond):
	}
	released := time.Now()
	lead.Release()
	var next *Leadership
	select {
	case next = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the second API did not lead after the first let go")
	}
	// One that had to wait gives the one before it time to notice it no longer leads.
	if waited := time.Since(released); waited < leadSettle(50*time.Millisecond) {
		t.Fatalf("led %v after the lock was let go, before the last leader could have noticed", waited)
	}
	select {
	case <-next.Lost():
		t.Fatal("lost without cause")
	case <-time.After(200 * time.Millisecond):
	}

	if _, err := first.pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, next.conn.PgConn().PID()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-next.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("a cut connection was not noticed")
	}
	again, err := first.Lead(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("lead after the leader's connection was cut: %v", err)
	}
	again.Release()

	short, cancelShort := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelShort()
	held, err := first.Lead(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if _, err := second.Lead(short, 50*time.Millisecond); err == nil {
		t.Fatal("waiting for the lead should end with its context")
	}
}
