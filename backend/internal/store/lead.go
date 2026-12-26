package store

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// leadLock is the advisory lock the API that changes things holds. Two can run at once for a while, when a pod
// is deleted and its replacement starts while it finishes what it was doing; the locks that keep changes apart are
// each process's own.
const leadLock int64 = 0x666a6f7264617069 // "fjordapi"

// Leadership is the advisory lock, held on a connection of its own. Postgres lets go of it when the connection
// ends, so another API may lead then: Lost tells.
type Leadership struct {
	mu       sync.Mutex // the connection is used by one at a time
	conn     *pgx.Conn
	lost     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
}

// Lead waits until no other API leads, checking every interval, and then checks the connection as often.
func (p *Postgres) Lead(ctx context.Context, every time.Duration) (*Leadership, error) {
	pooled, err := p.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	conn := pooled.Hijack() // the pool must not hand it out or close it
	// Postgres lets go of the lock when it learns the connection is dead. A node that dies without closing it
	// would otherwise keep the lock for the two hours of default keepalives: now it goes after about 25 seconds.
	if _, err := conn.Exec(ctx, `SET tcp_keepalives_idle = 10; SET tcp_keepalives_interval = 5; SET tcp_keepalives_count = 3`); err != nil {
		_ = conn.Close(context.Background())
		return nil, err
	}
	logged := false
	for {
		var got bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, leadLock).Scan(&got); err != nil {
			_ = conn.Close(context.Background())
			return nil, err
		}
		if got {
			break
		}
		if !logged {
			log.Printf("waiting for the api that runs to stop")
			logged = true
		}
		select {
		case <-ctx.Done():
			_ = conn.Close(context.Background())
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
	l := &Leadership{conn: conn, lost: make(chan struct{}), stop: make(chan struct{})}
	go l.watch(every)
	return l, nil
}

func (l *Leadership) watch(every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), every+5*time.Second)
		l.mu.Lock()
		err := l.conn.Ping(ctx)
		l.mu.Unlock()
		cancel()
		if err != nil {
			select {
			case <-l.stop: // released meanwhile
			default:
				log.Printf("the database connection that holds the lead failed: %v", err)
				close(l.lost)
			}
			return
		}
	}
}

// Lost is closed when the lock may have gone to another API.
func (l *Leadership) Lost() <-chan struct{} { return l.lost }

// Release lets go of the lock.
func (l *Leadership) Release() {
	l.stopOnce.Do(func() {
		close(l.stop)
		l.mu.Lock()
		defer l.mu.Unlock()
		_ = l.conn.Close(context.Background())
	})
}
