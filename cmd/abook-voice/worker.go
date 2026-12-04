package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/scheduler"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

// startQueue takes the scheduler lock, then runs the NOTIFY listener and the
// workers until ctx ends or stop is called. Without the lock (another server
// on the same database) the workers do not start and serve carries on.
func startQueue(ctx context.Context, cfg config.Config, log *slog.Logger, pool *pgxpool.Pool,
	st *pgstore.Store, reg *engine.Registry, as *audiostore.Store, obs scheduler.Observer,
) (stop func(), err error) {
	l := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey, Log: log}
	if err := l.Connect(ctx); err != nil {
		if errors.Is(err, db.ErrLocked) {
			log.Warn("queue workers not started", "reason", err.Error())
			return func() {}, nil
		}
		return nil, err
	}
	sched := &scheduler.Scheduler{
		Store: st, Engines: reg, Audio: as, Format: audio.Format(cfg.Audio.Format),
		Config: scheduler.Config(cfg.Queue), Observer: obs, Log: log,
	}
	l.OnLock = sched.SetLockHeld // no new claims while the lock is lost
	qctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		listenerDone := make(chan struct{})
		go func() {
			defer close(listenerDone)
			if err := l.Run(qctx, sched.Notify); err != nil {
				log.Error("queue listener stopped: stopping the workers", "err", err)
				cancel()
			}
		}()
		if err := sched.Run(qctx); err != nil {
			log.Error("queue stopped", "err", err)
		}
		cancel()
		<-listenerDone
		l.Close() // only now: the lock is held until every worker has stopped
	}()
	return func() { cancel(); <-done }, nil
}
