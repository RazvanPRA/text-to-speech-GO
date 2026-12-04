package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// QueueChannel is the NOTIFY channel of the work queue. The name is also
// written in queries/queue.sql (NotifyQueue); a test checks they agree.
const QueueChannel = "abv_queue"

// DevicesChannel is notified when a device is removed, so every server
// re-checks its connected devices. The name is also written in
// queries/devices.sql (NotifyDevices); a test checks they agree.
const DevicesChannel = "abv_devices"

// SchedulerLockKey is the session advisory lock held by the one process
// that runs the queue workers ("abvs").
const SchedulerLockKey int64 = 0x61627673

// ErrLocked means another process holds the listener's advisory lock.
var ErrLocked = errors.New("another server is running the queue on this database")

// Listener keeps a dedicated connection (outside the pool) that LISTENs on
// Channel and, when LockKey is set, holds that session advisory lock, so
// only one server runs the workers. Connect once, then Run.
type Listener struct {
	Pool       *pgxpool.Pool
	Channel    string
	LockKey    int64 // 0: no lock
	Log        *slog.Logger
	MinBackoff time.Duration // first reconnect delay (default 500 ms)
	MaxBackoff time.Duration // default 30 s
	// OnLock, if set, is called with false when the connection (and so the
	// lock) is lost, and with true once a reconnect holds it again. Workers
	// must not claim while it is false: another server may take over.
	OnLock func(held bool)

	mu   sync.Mutex
	conn *pgx.Conn
	pid  atomic.Uint32
}

// Connect opens the connection, takes the lock and starts listening. It
// returns ErrLocked when another server holds the lock.
func (l *Listener) Connect(ctx context.Context) error {
	if l.Channel == "" {
		return errors.New("listener: no channel")
	}
	conn, err := pgx.ConnectConfig(ctx, l.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return fmt.Errorf("listener connect: %w", err)
	}
	fail := func(err error) error {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cctx)
		return err
	}
	if l.LockKey != 0 {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", l.LockKey).Scan(&got); err != nil {
			return fail(fmt.Errorf("listener lock: %w", err))
		}
		if !got {
			return fail(ErrLocked)
		}
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{l.Channel}.Sanitize()); err != nil {
		return fail(fmt.Errorf("listen: %w", err))
	}
	l.mu.Lock()
	l.conn = conn
	l.mu.Unlock()
	l.pid.Store(conn.PgConn().PID())
	return nil
}

// Run calls wake for every notification, and once after each reconnect
// (notifications sent while disconnected are lost). It reconnects with
// backoff and returns nil when ctx ends, or ErrLocked when a reconnect finds
// the lock taken by another server (the lock dies with the connection).
// Connect must have succeeded first. The connection, and the lock, stay
// open after Run returns: call Close once the workers have stopped.
func (l *Listener) Run(ctx context.Context, wake func()) error {
	minB, maxB := l.MinBackoff, l.MaxBackoff
	if minB <= 0 {
		minB = 500 * time.Millisecond
	}
	if maxB <= 0 {
		maxB = 30 * time.Second
	}
	backoff := minB
	for {
		l.mu.Lock()
		conn := l.conn
		l.mu.Unlock()
		if conn != nil {
			_, err := conn.WaitForNotification(ctx)
			if ctx.Err() != nil {
				return nil
			}
			if err == nil {
				backoff = minB
				wake()
				continue
			}
			l.logWarn("listener lost its connection", err)
			l.Close()
			l.setLock(false)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxB)
		if err := l.Connect(ctx); err != nil {
			if errors.Is(err, ErrLocked) {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			l.logWarn("listener reconnect failed", err)
			continue
		}
		l.setLock(true)
		wake()
	}
}

// Close closes the connection and releases the lock. Safe to call twice.
func (l *Listener) Close() {
	l.mu.Lock()
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}
}

func (l *Listener) setLock(held bool) {
	if l.OnLock != nil {
		l.OnLock(held)
	}
}

func (l *Listener) logWarn(msg string, err error) {
	if l.Log != nil {
		l.Log.Warn(msg, "channel", l.Channel, "err", err)
	}
}

// PID is the backend process id of the current connection (0 when closed).
func (l *Listener) PID() uint32 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return 0
	}
	return l.pid.Load()
}
