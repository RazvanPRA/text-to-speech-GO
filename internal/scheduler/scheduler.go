// Package scheduler runs the synthesis workers over the Postgres queue
// (store.QueueStore). Each registered model gets as many workers as it has
// instances; a worker claims one sentence, serves it from the audio cache or
// synthesizes and stores it, then records it. Every store call after the
// claim is fenced by the claim's attempt, so a cancelled job, a crash and
// restart, or a stale worker can never record a sentence twice.
//
// Book text never leaves this package except to the engine: logs and events
// carry the claim (job/chapter/idx, sha1 and length) and an error code.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Config tunes the workers. Zero values take the defaults below.
type Config struct {
	MaxAttempts  int           // tries per sentence, crashes included (3)
	RetryBase    time.Duration // first retry delay, doubled per attempt (5 s)
	PollInterval time.Duration // fallback wake-up when no NOTIFY arrives (5 s)
	SynthTimeout time.Duration // one synthesis (2 min)
}

func (c Config) withDefaults() Config {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.RetryBase <= 0 {
		c.RetryBase = 5 * time.Second
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 5 * time.Second
	}
	if c.SynthTimeout <= 0 {
		c.SynthTimeout = 2 * time.Minute
	}
	return c
}

// Error codes recorded on a sentence and sent in events.
const (
	CodeNoText       = "no_text"       // the text was purged before synthesis
	CodeUnknownVoice = "unknown_voice" // permanent
	CodeEmptyText    = "empty_text"    // permanent
	CodeUnknownModel = "unknown_model" // permanent
	CodeTimeout      = "timeout"
	CodeEngine       = "engine"
	CodeAudio        = "audio" // encoding or writing the audio
	CodeCache        = "cache" // reading the audio cache
	CodePanic        = "panic"
)

// Event describes one finished sentence.
type Event struct {
	JobID      string
	Chapter    int
	Idx        int
	TextSHA1   [20]byte
	Cached     bool    // served from the audio cache, no synthesis
	DurationMs int     // audio length
	RTF        float64 // synthesis time / audio time (0 when cached)
	Code       string  // error code (SentenceFailed only)
	Settled    store.Settled
}

// Observer receives progress (the S6 hub pushes it to the phone). Methods
// are called from worker goroutines, concurrently, and must not block long.
type Observer interface {
	SentenceDone(Event)
	SentenceFailed(Event)
	ChapterSettled(jobID string, chapter int, status store.ChapterStatus)
	JobFinished(jobID string)
}

// NopObserver ignores every event.
type NopObserver struct{}

// SentenceDone implements Observer.
func (NopObserver) SentenceDone(Event) {}

// SentenceFailed implements Observer.
func (NopObserver) SentenceFailed(Event) {}

// ChapterSettled implements Observer.
func (NopObserver) ChapterSettled(string, int, store.ChapterStatus) {}

// JobFinished implements Observer.
func (NopObserver) JobFinished(string) {}

// Scheduler runs the workers. Set the fields, then call Run once.
type Scheduler struct {
	Store    store.QueueStore
	Engines  *engine.Registry
	Audio    *audiostore.Store
	Format   audio.Format // what is stored and sent: aac | pcm16
	Config   Config
	Observer Observer // nil: NopObserver
	Log      *slog.Logger

	mu     sync.Mutex
	signal chan struct{} // closed by Notify, then replaced

	lockLost atomic.Bool // see SetLockHeld

	abandonOnStop bool // tests: stop like a crash, without releasing claims
}

// SetLockHeld pauses claiming while the scheduler lock is lost (false) and
// resumes it (true). Sentences already claimed finish normally. Connect it to
// db.Listener.OnLock.
func (s *Scheduler) SetLockHeld(held bool) {
	s.lockLost.Store(!held)
	if held {
		s.Notify()
	}
}

// Notify wakes every idle worker (a job was closed, a chapter boosted, a
// claim released). It never blocks; call it from the NOTIFY listener.
func (s *Scheduler) Notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signal != nil {
		close(s.signal)
	}
	s.signal = make(chan struct{})
}

func (s *Scheduler) wakeup() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signal == nil {
		s.signal = make(chan struct{})
	}
	return s.signal
}

// Run recovers the claims of a previous run, then runs the workers until
// ctx ends. A sentence under synthesis when ctx ends is released (its
// attempt not counted) unless its audio is ready, in which case it is
// recorded first. Only one Run may use a database at a time (db.Listener's
// lock guards that).
func (s *Scheduler) Run(ctx context.Context) error {
	s.Config = s.Config.withDefaults()
	if s.Observer == nil {
		s.Observer = NopObserver{}
	}
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	requeued, failed, err := s.Store.RecoverClaims(ctx, s.Config.MaxAttempts)
	if err != nil {
		return fmt.Errorf("recover claims: %w", err)
	}
	if requeued+failed > 0 {
		s.Log.Warn("recovered claims of an interrupted run", "requeued", requeued, "failed", failed)
	}
	var wg sync.WaitGroup
	for _, m := range s.Engines.Models() {
		for range m.Instances {
			wg.Add(1)
			go func() { defer wg.Done(); s.worker(ctx, m) }()
		}
	}
	s.Log.Info("queue workers started", "models", len(s.Engines.Models()))
	wg.Wait()
	return nil
}

func (s *Scheduler) worker(ctx context.Context, m engine.ModelInfo) {
	idle := time.NewTimer(0)
	defer idle.Stop()
	for ctx.Err() == nil {
		wake := s.wakeup() // taken before claiming, so a NOTIFY during the claim is not lost
		var (
			c   store.Claim
			ok  bool
			err error
		)
		if !s.lockLost.Load() {
			c, ok, err = s.Store.ClaimNext(ctx, m.ID)
		}
		if err != nil && ctx.Err() == nil {
			s.Log.Error("claim failed", "model", m.ID, "err", err)
		}
		if err == nil && ok {
			s.safeProcess(ctx, m, c)
			continue
		}
		idle.Reset(s.Config.PollInterval)
		select {
		case <-ctx.Done():
		case <-wake:
		case <-idle.C:
		}
	}
}

// storeCtx outlives a shutdown long enough to record finished work.
func storeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

// safeProcess keeps a panic (audio store, observer) from taking the server
// down: the claim is retried like any failure. The panic value is not
// logged, it may hold text.
func (s *Scheduler) safeProcess(ctx context.Context, m engine.ModelInfo, c store.Claim) {
	defer func() {
		if recover() != nil {
			s.attemptFailed(ctx, c, CodePanic, errors.New("panic while processing a sentence"))
		}
	}()
	s.process(ctx, m, c)
}

func (s *Scheduler) process(ctx context.Context, m engine.ModelInfo, c store.Claim) {
	if !c.HasText {
		s.fail(ctx, c, CodeNoText, nil)
		return
	}
	key := s.Audio.Key(audiostore.KeyInput{
		Model: c.Model, ModelRev: m.Rev, Voice: c.Voice, Format: s.Format, Text: c.Text,
	})
	enc, hit, err := s.Audio.Get(ctx, key)
	if err != nil {
		s.attemptFailed(ctx, c, CodeCache, err)
		return
	}
	var rtf float64
	if !hit {
		t0 := time.Now()
		a, code, err := s.synthesize(ctx, c)
		if err != nil {
			s.attemptFailed(ctx, c, code, err)
			return
		}
		synth := time.Since(t0)
		pctx, cancel := storeCtx(ctx) // the audio exists: store it even while stopping
		enc, err = s.Audio.Put(pctx, key, a, s.Format)
		cancel()
		if err != nil {
			s.attemptFailed(ctx, c, CodeAudio, err)
			return
		}
		rtf = synth.Seconds() / math.Max(float64(enc.DurationMs)/1000, 1e-3)
	}
	if s.abandonOnStop && ctx.Err() != nil {
		return // a killed process records nothing more
	}
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	r, err := s.Store.CompleteClaim(sctx, c, key, enc.DurationMs)
	if err != nil {
		s.Log.Error("record sentence failed", "claim", c, "err", err)
		return // still 'synth': the next start recovers it
	}
	if !r.Changed {
		s.Log.Debug("sentence no longer wanted (cancelled or reclaimed)", "claim", c)
		return
	}
	s.observe(func() {
		s.Observer.SentenceDone(Event{
			JobID: c.JobID, Chapter: c.Chapter, Idx: c.Idx, TextSHA1: c.TextSHA1,
			Cached: hit, DurationMs: enc.DurationMs, RTF: rtf, Settled: r,
		})
	})
	s.settled(c, r)
}

// synthesize runs the engine and turns a panic into an error.
func (s *Scheduler) synthesize(ctx context.Context, c store.Claim) (a engine.Audio, code string, err error) {
	defer func() {
		if p := recover(); p != nil {
			a, code, err = engine.Audio{}, CodePanic, errors.New("engine panicked") // the value may hold text
		}
	}()
	sctx, cancel := context.WithTimeout(ctx, s.Config.SynthTimeout)
	defer cancel()
	a, err = s.Engines.Synthesize(sctx, c.Model, engine.Request{Voice: c.Voice, Text: c.Text, Lang: c.Lang})
	switch {
	case err == nil:
		return a, "", nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return a, CodeTimeout, err
	case errors.Is(err, engine.ErrUnknownVoice):
		return a, CodeUnknownVoice, err
	case errors.Is(err, engine.ErrEmptyText):
		return a, CodeEmptyText, err
	case errors.Is(err, engine.ErrUnknownModel):
		return a, CodeUnknownModel, err
	}
	return a, CodeEngine, err
}

func permanent(code string) bool {
	switch code {
	case CodeNoText, CodeUnknownVoice, CodeEmptyText, CodeUnknownModel:
		return true
	}
	return false
}

// attemptFailed releases the claim when the server is stopping, otherwise
// schedules a retry or, for a permanent error or the last attempt, fails it.
func (s *Scheduler) attemptFailed(ctx context.Context, c store.Claim, code string, err error) {
	if ctx.Err() != nil {
		s.stopping(c)
		return
	}
	if permanent(code) || c.Attempt >= s.Config.MaxAttempts {
		s.fail(ctx, c, code, err)
		return
	}
	delay := s.Config.RetryBase << min(c.Attempt-1, 10)
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	if _, rerr := s.Store.RetryClaim(sctx, c, code, time.Now().Add(delay)); rerr != nil {
		s.Log.Error("schedule retry failed", "claim", c, "err", rerr)
		return
	}
	s.Log.Warn("sentence failed, will retry", "claim", c, "code", code, "retryIn", delay, "err", err)
}

func (s *Scheduler) fail(ctx context.Context, c store.Claim, code string, err error) {
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	r, ferr := s.Store.FailClaim(sctx, c, code)
	if ferr != nil {
		s.Log.Error("record failure failed", "claim", c, "err", ferr)
		return
	}
	if !r.Changed {
		return
	}
	s.Log.Warn("sentence failed", "claim", c, "code", code, "err", err)
	s.observe(func() {
		s.Observer.SentenceFailed(Event{JobID: c.JobID, Chapter: c.Chapter, Idx: c.Idx, TextSHA1: c.TextSHA1, Code: code, Settled: r})
	})
	s.settled(c, r)
}

// stopping gives an interrupted claim back without counting the attempt.
func (s *Scheduler) stopping(c store.Claim) {
	if s.abandonOnStop {
		return
	}
	sctx, cancel := storeCtx(context.Background())
	defer cancel()
	if _, err := s.Store.ReleaseClaim(sctx, c); err != nil {
		s.Log.Error("release claim failed", "claim", c, "err", err)
	}
}

func (s *Scheduler) settled(c store.Claim, r store.Settled) {
	if r.ChapterSettled {
		s.observe(func() { s.Observer.ChapterSettled(c.JobID, c.Chapter, r.ChapterStatus) })
	}
	if r.JobFinished {
		s.observe(func() { s.Observer.JobFinished(c.JobID) })
	}
}

// observe isolates one Observer call: a bug there must not lose the events
// after it or take the worker down. The panic value is not logged.
func (s *Scheduler) observe(f func()) {
	defer func() {
		if recover() != nil {
			s.Log.Error("observer panicked")
		}
	}()
	f()
}
