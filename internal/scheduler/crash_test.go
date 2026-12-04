package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

// TestCrashMidJobThenRestartFinishesWithoutDuplicates is S5's "done when":
// a server killed mid-job (claims left in 'synth', nothing released) and
// started again finishes the job, and every sentence and chapter is
// recorded exactly once.
func TestCrashMidJobThenRestartFinishesWithoutDuplicates(t *testing.T) {
	poolA := dbtest.New(t, false)
	ctx := context.Background()
	audioDir := t.TempDir()

	newSched := func(st store.Store, hook func(context.Context, string, int) error, rec *recorder) (*Scheduler, *scripted) {
		m := &scripted{Model: fake.New(fake.Options{MsPerRune: 5, MinMs: 50}), calls: map[string]int{}, hook: hook}
		reg := engine.NewRegistry()
		if err := reg.Register(engine.Spec{ID: "fake", Kind: engine.KindFake, Rev: "fake-1", Voices: m.Voices(), Instances: 2,
			New: func() (engine.Model, error) { return m, nil }}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		return &Scheduler{
			Store: st, Engines: reg, Format: audio.FormatPCM16, Observer: rec,
			Audio:  &audiostore.Store{Dir: audioDir, Index: st, Encoder: audio.Encoder{TempDir: audioDir}, PeakDB: -1, Locks: keylock.New()},
			Config: Config{PollInterval: 10 * time.Millisecond, RetryBase: time.Millisecond},
			Log:    slog.New(slog.DiscardHandler),
		}, m
	}

	stA := pgstore.New(poolA)
	job(t, stA, "book", "fake-a", store.PriorityPrepare, 6, 6, 6)

	// Run A: one sentence hangs in the engine until the "kill".
	hung := make(chan struct{})
	var hungOnce atomic.Bool
	recA := newRecorder()
	a, _ := newSched(stA, func(ctx context.Context, text string, call int) error {
		if text == "book-1-2." && call == 1 && hungOnce.CompareAndSwap(false, true) {
			close(hung)
			<-ctx.Done()
			return ctx.Err()
		}
		time.Sleep(2 * time.Millisecond)
		return nil
	}, recA)
	a.abandonOnStop = true
	actx, kill := context.WithCancel(ctx)
	doneA := make(chan error, 1)
	go func() { doneA <- a.Run(actx) }()
	<-hung
	waitFor(t, "some progress before the kill", func() bool {
		recA.mu.Lock()
		defer recA.mu.Unlock()
		return len(recA.done) >= 5
	})
	kill()
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
	poolA.Close() // the process is gone

	// Run B: a fresh process on a fresh pool.
	poolB, err := db.Open(ctx, poolA.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer poolB.Close()
	stB := pgstore.New(poolB)

	orphans := 0
	for ch := range 3 {
		for _, s := range sentencesOf(t, stB, "book", ch) {
			if s.Status == "synth" {
				orphans++
			}
		}
	}
	if orphans == 0 {
		t.Fatal("the kill left no claim behind: the test proves nothing")
	}

	recB := newRecorder()
	b, mB := newSched(stB, nil, recB)
	bctx, stopB := context.WithCancel(ctx)
	doneB := make(chan error, 1)
	go func() { doneB <- b.Run(bctx) }()
	waitFor(t, "job finished after restart", func() bool { return recB.finished("book") })
	stopB()
	if err := <-doneB; err != nil {
		t.Fatal(err)
	}

	j, err := stB.GetJob(ctx, "book")
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobDone || j.Done != 18 || j.Total != 18 {
		t.Fatalf("job %+v", j)
	}
	chs, _ := stB.ListChapters(ctx, "book")
	for _, c := range chs {
		if c.Status != store.ChapterReady || c.Done != 6 || c.SentenceCount != 6 {
			t.Fatalf("chapter %+v", c)
		}
		if n := recA.chapters[fmt.Sprintf("book/%d", c.Idx)] + recB.chapters[fmt.Sprintf("book/%d", c.Idx)]; n != 1 {
			t.Fatalf("chapter %d settled %d times", c.Idx, n)
		}
	}
	events := map[string]int{}
	for _, ev := range append(recA.done, recB.done...) {
		events[fmt.Sprintf("%d/%d", ev.Chapter, ev.Idx)]++
	}
	if len(events) != 18 {
		t.Fatalf("%d sentences reported, want 18", len(events))
	}
	for k, n := range events {
		if n != 1 {
			t.Fatalf("sentence %s reported %d times", k, n)
		}
	}
	for ch := range 3 {
		for _, s := range sentencesOf(t, stB, "book", ch) {
			if s.Status != "done" {
				t.Fatalf("sentence %d/%d %s", ch, s.Idx, s.Status)
			}
		}
	}
	hungS := sentencesOf(t, stB, "book", 1)[2]
	if hungS.Attempts != 2 {
		t.Fatalf("hung sentence attempts %d, want 2 (crash counted)", hungS.Attempts)
	}
	if recA.jobs["book"]+recB.jobs["book"] != 1 || mB.total() > 18-len(recA.done) {
		t.Fatalf("job finished %d times; run B synthesized %d", recA.jobs["book"]+recB.jobs["book"], mB.total())
	}
}
