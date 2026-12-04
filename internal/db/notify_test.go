package db_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbq"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
)

func waitWake(t *testing.T, wake <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-wake:
	case <-time.After(10 * time.Second):
		t.Fatalf("no wake-up: %s", what)
	}
}

func TestListenerNotifyLockReconnect(t *testing.T) {
	pool := dbtest.New(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var lockEvents []bool
	var lockMu sync.Mutex
	l := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey, MinBackoff: 20 * time.Millisecond,
		OnLock: func(held bool) { lockMu.Lock(); lockEvents = append(lockEvents, held); lockMu.Unlock() }}
	if err := l.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 16)
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx, func() { wake <- struct{}{} }) }()

	// The NOTIFY in queue.sql uses the same channel name.
	if err := dbq.New(pool).NotifyQueue(ctx); err != nil {
		t.Fatal(err)
	}
	waitWake(t, wake, "NotifyQueue")

	// A second server on the same database does not get the lock.
	other := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey}
	if err := other.Connect(ctx); !errors.Is(err, db.ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}

	// Killing the backend: Run reconnects, re-takes the lock and wakes.
	pid := l.PID()
	if _, err := pool.Exec(ctx, "SELECT pg_terminate_backend($1)", int32(pid)); err != nil { //nolint:gosec // a pid
		t.Fatal(err)
	}
	waitWake(t, wake, "reconnect")
	if l.PID() == 0 || l.PID() == pid {
		t.Fatalf("pid after reconnect %d (was %d)", l.PID(), pid)
	}
	if _, err := pool.Exec(ctx, "SELECT pg_notify($1, '')", db.QueueChannel); err != nil {
		t.Fatal(err)
	}
	waitWake(t, wake, "notify after reconnect")
	lockMu.Lock()
	if fmt.Sprint(lockEvents) != "[false true]" {
		t.Fatalf("lock events %v", lockEvents)
	}
	lockMu.Unlock()

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	// Run returned but still holds the lock until Close (the workers may
	// still be finishing).
	if err := other.Connect(context.Background()); !errors.Is(err, db.ErrLocked) {
		t.Fatalf("lock released before Close: %v", err)
	}
	l.Close()
	l.Close()
	if err := other.Connect(context.Background()); err != nil {
		t.Fatalf("lock after stop: %v", err)
	}
	other.Close()
}

func TestListenerReconnectFindsLockTaken(t *testing.T) {
	pool := dbtest.New(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey, MinBackoff: 200 * time.Millisecond}
	if err := l.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx, func() {}) }()
	if _, err := pool.Exec(ctx, "SELECT pg_terminate_backend($1)", int32(l.PID())); err != nil { //nolint:gosec // a pid
		t.Fatal(err)
	}
	// Another server grabs the lock while this one waits to reconnect.
	other := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := other.Connect(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock not released by the killed backend: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer other.Close()
	select {
	case err := <-done:
		if !errors.Is(err, db.ErrLocked) {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after losing the lock")
	}
}

// Any number of servers may listen on the devices channel: it takes no lock.
func TestDevicesChannelMatchesQuery(t *testing.T) {
	pool := dbtest.New(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listeners := make([]*db.Listener, 2)
	wakes := make([]chan struct{}, 2)
	var running sync.WaitGroup
	for i := range listeners {
		l := &db.Listener{Pool: pool, Channel: db.DevicesChannel}
		if err := l.Connect(ctx); err != nil {
			t.Fatal(err)
		}
		listeners[i], wakes[i] = l, make(chan struct{}, 4)
		running.Add(1)
		go func() { defer running.Done(); _ = l.Run(ctx, func() { wakes[i] <- struct{}{} }) }()
	}
	if err := dbq.New(pool).NotifyDevices(ctx); err != nil {
		t.Fatal(err)
	}
	for _, w := range wakes {
		waitWake(t, w, "NotifyDevices")
	}
	cancel()
	running.Wait() // Close only once Run has returned: a pgx conn is not shared
	for _, l := range listeners {
		l.Close()
	}
}
