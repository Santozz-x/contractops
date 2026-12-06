package postgres

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"contractops/internal/storage"
)

// Lock is a session-level PostgreSQL advisory lock bound to one dedicated
// connection. It is lost if that connection dies; Lost is closed when that is
// detected so the holder can stop doing singleton work.
type Lock struct {
	name string
	conn *pgxpool.Conn

	mu       sync.Mutex
	released bool
	lost     chan struct{}
	stop     chan struct{}
	done     chan struct{}
}

// TryLock tries to take the named advisory lock without blocking. It returns
// (nil, false, nil) when another session holds it. pingEvery is how often the
// holder checks that its connection (and so the lock) is still alive.
func (d *DB) TryLock(ctx context.Context, name string, pingEvery time.Duration) (storage.Lease, bool, error) {
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return nil, false, mapError(err)
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, name).Scan(&ok); err != nil {
		conn.Release()
		return nil, false, mapError(err)
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}
	if pingEvery <= 0 {
		pingEvery = 2 * time.Second
	}
	l := &Lock{name: name, conn: conn, lost: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
	go l.watch(pingEvery)
	return l, true, nil
}

func (l *Lock) watch(every time.Duration) {
	defer close(l.done)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			l.mu.Lock()
			if l.released {
				l.mu.Unlock()
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), every)
			var one int
			err := l.conn.QueryRow(ctx, `SELECT 1`).Scan(&one)
			cancel()
			l.mu.Unlock()
			if err != nil {
				close(l.lost)
				return
			}
		}
	}
}

// Lost is closed when the connection holding the lock stopped answering.
func (l *Lock) Lost() <-chan struct{} { return l.lost }

// Release unlocks and returns the connection to the pool. If unlocking fails
// the connection is closed, which drops the lock server-side. Safe to call twice.
func (l *Lock) Release(ctx context.Context) error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	l.mu.Unlock()
	close(l.stop)
	<-l.done

	var ok bool
	err := l.conn.QueryRow(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, l.name).Scan(&ok)
	if err != nil || !ok {
		// Make sure the session (and the lock with it) really goes away.
		_ = l.conn.Conn().Close(context.WithoutCancel(ctx))
		l.conn.Release()
		if err == nil {
			err = errors.New("storage: advisory lock was not held")
		}
		return err
	}
	l.conn.Release()
	return nil
}
