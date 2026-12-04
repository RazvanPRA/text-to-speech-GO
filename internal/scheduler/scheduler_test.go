package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

// scripted is the fake engine with a per-call hook and a call counter.
type scripted struct {
	*fake.Model
	mu    sync.Mutex
	calls map[string]int
	hook  func(ctx context.Context, text string, call int) error
}

func (m *scripted) Synthesize(ctx context.Context, r engine.Request) (engine.Audio, error) {
	m.mu.Lock()
	m.calls[r.Text]++
	n := m.calls[r.Text]
	hook := m.hook
	m.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, r.Text, n); err != nil {
			return engine.Audio{}, err
		}
	}
	return m.Model.Synthesize(ctx, r)
}

func (m *scripted) total() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		n += c
	}
	return n
}

// recorder is an Observer that keeps every event.
type recorder struct {
	mu       sync.Mutex
	done     []Event
	failed   []Event
	chapters map[string]int // "job/chapter" → settle count
	jobs     map[string]int
}

func newRecorder() *recorder { return &recorder{chapters: map[string]int{}, jobs: map[string]int{}} }

func (r *recorder) SentenceDone(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = append(r.done, e)
}

func (r *recorder) SentenceFailed(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = append(r.failed, e)
}

func (r *recorder) ChapterSettled(job string, ch int, _ store.ChapterStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chapters[fmt.Sprintf("%s/%d", job, ch)]++
}

func (r *recorder) JobFinished(job string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs[job]++
}

func (r *recorder) finished(job string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[job] > 0
}

type env struct {
	st    *memstore.Store
	model *scripted
	rec   *recorder
	s     *Scheduler
	logs  *bytes.Buffer
	stop  func() // cancels Run and waits for it
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func newEnv(t *testing.T, instances int, cfg Config, hook func(context.Context, string, int) error) *env {
	t.Helper()
	st := memstore.New(nil)
	m := &scripted{Model: fake.New(fake.Options{MsPerRune: 5, MinMs: 50}), calls: map[string]int{}, hook: hook}
	reg := engine.NewRegistry()
	if err := reg.Register(engine.Spec{
		ID: "fake", Kind: engine.KindFake, Rev: "fake-1", Voices: m.Voices(), Instances: instances,
		New: func() (engine.Model, error) { return m, nil },
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	dir := t.TempDir()
	logs := &lockedBuffer{}
	rec := newRecorder()
	if cfg.PollInterval == 0 {
		cfg.PollInterval = time.Hour // prove that NOTIFY (OnNotify) wakes the workers
	}
	s := &Scheduler{
		Store:   st,
		Engines: reg,
		Audio: &audiostore.Store{
			Dir: dir, Index: st, Encoder: audio.Encoder{TempDir: dir}, PeakDB: -1, Locks: keylock.New(),
		},
		Format:   audio.FormatPCM16,
		Config:   cfg,
		Observer: rec,
		Log:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	st.OnNotify(s.Notify)
	e := &env{st: st, model: m, rec: rec, s: s}
	e.logs = &logs.b
	t.Cleanup(func() {
		if e.stop != nil {
			e.stop()
		}
	})
	return e
}

func (e *env) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.s.Run(ctx) }()
	e.stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
		e.stop = nil
	}
}

// job creates and closes a job; chapter c has n[c] sentences "<id>-<c>-<i>.".
func job(t *testing.T, st store.Store, id, voice string, p store.Priority, n ...int) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.CreateJob(ctx, store.NewJob{ID: id, BookID: "b", Model: "fake", Voice: voice, Lang: "en-US",
		Priority: p, ChapterCount: len(n)}); err != nil {
		t.Fatal(err)
	}
	for ch, cnt := range n {
		in := make([]store.SentenceInput, cnt)
		for i := range in {
			in[i] = store.SentenceInput{Idx: i, Text: fmt.Sprintf("%s-%d-%d.", id, ch, i)}
		}
		if err := st.AddChapter(ctx, id, ch, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CloseJob(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func sentencesOf(t *testing.T, st store.Store, id string, ch int) []store.Sentence {
	t.Helper()
	ss, err := st.ChapterSentences(context.Background(), id, ch)
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

func TestRunsJobToCompletion(t *testing.T) {
	e := newEnv(t, 3, Config{}, nil)
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 5, 5, 5)
	waitFor(t, "job finished", func() bool { return e.rec.finished("j") })
	e.stop()

	seen := map[string]bool{}
	for _, ev := range e.rec.done {
		k := fmt.Sprintf("%d/%d", ev.Chapter, ev.Idx)
		if seen[k] || ev.Cached || ev.DurationMs <= 0 {
			t.Fatalf("event %+v (seen %v)", ev, seen[k])
		}
		seen[k] = true
	}
	if len(seen) != 15 || e.model.total() != 15 || len(e.rec.failed) != 0 {
		t.Fatalf("done %d synth %d failed %d", len(seen), e.model.total(), len(e.rec.failed))
	}
	for ch := range 3 {
		if e.rec.chapters[fmt.Sprintf("j/%d", ch)] != 1 {
			t.Fatalf("chapter settles %v", e.rec.chapters)
		}
		for _, s := range sentencesOf(t, e.st, "j", ch) {
			if s.Status != "done" || !s.HasText { // text stays until the phone acks
				t.Fatalf("sentence %+v", s)
			}
		}
	}
	j, _ := e.st.GetJob(context.Background(), "j")
	if j.Status != store.JobDone || j.Done != 15 || e.rec.jobs["j"] != 1 {
		t.Fatalf("job %+v finished %d", j, e.rec.jobs["j"])
	}
}

func TestPriorityAndBoostOrder(t *testing.T) {
	e := newEnv(t, 1, Config{}, nil)
	job(t, e.st, "a", "fake-a", store.PriorityPrepare, 2, 2)
	job(t, e.st, "b", "fake-a", store.PrioritySoon, 2)
	if err := e.st.BoostChapter(context.Background(), "a", 1, store.PriorityNow); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	waitFor(t, "both jobs", func() bool { return e.rec.finished("a") && e.rec.finished("b") })
	e.stop()
	var got []string
	for _, ev := range e.rec.done {
		got = append(got, fmt.Sprintf("%s%d.%d", ev.JobID, ev.Chapter, ev.Idx))
	}
	want := "[a1.0 a1.1 b0.0 b0.1 a0.0 a0.1]"
	if fmt.Sprint(got) != want {
		t.Fatalf("order %v, want %s", got, want)
	}
}

func TestCacheHitSkipsSynthesis(t *testing.T) {
	e := newEnv(t, 2, Config{}, nil)
	e.start(t)
	job(t, e.st, "x", "fake-a", store.PriorityPrepare, 3)
	waitFor(t, "first job", func() bool { return e.rec.finished("x") })
	// Same texts, same voice: a second job id, e.g. the book prepared again.
	ctx := context.Background()
	if _, _, err := e.st.CreateJob(ctx, store.NewJob{ID: "y", BookID: "b", Model: "fake", Voice: "fake-a", Lang: "en-US", Priority: store.PriorityPrepare}); err != nil {
		t.Fatal(err)
	}
	in := []store.SentenceInput{{Idx: 0, Text: "x-0-0."}, {Idx: 1, Text: "x-0-1."}, {Idx: 2, Text: "x-0-2."}}
	if err := e.st.AddChapter(ctx, "y", 0, in); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CloseJob(ctx, "y"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second job", func() bool { return e.rec.finished("y") })
	e.stop()
	if e.model.total() != 3 {
		t.Fatalf("synthesized %d times, want 3", e.model.total())
	}
	for _, ev := range e.rec.done {
		if ev.JobID == "y" && (!ev.Cached || ev.RTF != 0) {
			t.Fatalf("not served from cache: %+v", ev)
		}
	}
}

var errFlaky = errors.New("flaky engine")

func TestRetryThenSuccess(t *testing.T) {
	e := newEnv(t, 1, Config{RetryBase: time.Millisecond, PollInterval: 5 * time.Millisecond}, func(_ context.Context, _ string, call int) error {
		if call == 1 {
			return errFlaky
		}
		return nil
	})
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 2)
	waitFor(t, "job", func() bool { return e.rec.finished("j") })
	e.stop()
	for _, s := range sentencesOf(t, e.st, "j", 0) {
		if s.Status != "done" || s.Attempts != 2 || s.ErrorCode != "" {
			t.Fatalf("sentence %+v", s)
		}
	}
	if len(e.rec.done) != 2 || len(e.rec.failed) != 0 {
		t.Fatalf("done %d failed %d", len(e.rec.done), len(e.rec.failed))
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	e := newEnv(t, 1, Config{MaxAttempts: 3, RetryBase: time.Millisecond, PollInterval: 5 * time.Millisecond},
		func(context.Context, string, int) error { return errFlaky })
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 1)
	waitFor(t, "job", func() bool { return e.rec.finished("j") })
	e.stop()
	s := sentencesOf(t, e.st, "j", 0)[0]
	if s.Status != "failed" || s.Attempts != 3 || s.ErrorCode != CodeEngine || s.HasText {
		t.Fatalf("sentence %+v", s)
	}
	if len(e.rec.failed) != 1 || e.rec.failed[0].Code != CodeEngine || e.model.total() != 3 {
		t.Fatalf("failed %+v synth %d", e.rec.failed, e.model.total())
	}
	chs, _ := e.st.ListChapters(context.Background(), "j")
	if chs[0].Status != store.ChapterFailed {
		t.Fatalf("chapter %s", chs[0].Status)
	}
}

func TestPermanentErrorFailsAtOnce(t *testing.T) {
	e := newEnv(t, 1, Config{RetryBase: time.Millisecond}, nil)
	e.start(t)
	job(t, e.st, "j", "no-such-voice", store.PriorityPrepare, 2)
	waitFor(t, "job", func() bool { return e.rec.finished("j") })
	e.stop()
	for _, s := range sentencesOf(t, e.st, "j", 0) {
		if s.Status != "failed" || s.Attempts != 1 || s.ErrorCode != CodeUnknownVoice || s.HasText {
			t.Fatalf("sentence %+v", s)
		}
	}
}

func TestCancelDuringSynthesisReportsNothing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	e := newEnv(t, 1, Config{}, func(context.Context, string, int) error {
		close(started)
		<-release
		return nil
	})
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 1)
	<-started
	if err := e.st.CancelJob(context.Background(), "j"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, "audio stored", func() bool { n, _ := e.st.CacheTotalBytes(context.Background()); return n > 0 })
	time.Sleep(20 * time.Millisecond)
	e.stop()
	if len(e.rec.done)+len(e.rec.failed)+len(e.rec.chapters)+len(e.rec.jobs) != 0 {
		t.Fatalf("events after cancel: %+v", e.rec)
	}
	j, _ := e.st.GetJob(context.Background(), "j")
	if j.Status != store.JobCancelled || j.Done != 0 {
		t.Fatalf("job %+v", j)
	}
}

func TestShutdownReleasesClaim(t *testing.T) {
	started := make(chan struct{})
	e := newEnv(t, 1, Config{}, func(ctx context.Context, _ string, _ int) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 1)
	<-started
	e.stop()
	s := sentencesOf(t, e.st, "j", 0)[0]
	if s.Status != "pending" || s.Attempts != 0 || !s.HasText {
		t.Fatalf("after shutdown %+v", s)
	}
}

func TestLogsNeverContainText(t *testing.T) {
	const secret = "Secret sentence of a copyrighted book"
	e := newEnv(t, 2, Config{MaxAttempts: 2, RetryBase: time.Millisecond, PollInterval: 5 * time.Millisecond},
		func(context.Context, string, int) error { return fmt.Errorf("engine choked: %w", errFlaky) })
	e.start(t)
	ctx := context.Background()
	if _, _, err := e.st.CreateJob(ctx, store.NewJob{ID: "j", BookID: "b", Model: "fake", Voice: "fake-a", Lang: "en-US"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddChapter(ctx, "j", 0, []store.SentenceInput{{Idx: 0, Text: secret}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CloseJob(ctx, "j"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "job", func() bool { return e.rec.finished("j") })
	e.stop()
	out := e.logs.String()
	if bytes.Contains([]byte(out), []byte("Secret")) || len(out) == 0 {
		t.Fatalf("logs leak text or are empty:\n%s", out)
	}
	sum := store.TextSHA1(secret)
	if !bytes.Contains([]byte(out), fmt.Appendf(nil, "%x", sum)) {
		t.Fatalf("logs do not identify the sentence by sha1:\n%s", out)
	}
}

func TestNoClaimsWhileLockLost(t *testing.T) {
	e := newEnv(t, 1, Config{PollInterval: 5 * time.Millisecond}, nil)
	e.s.SetLockHeld(false)
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 2)
	time.Sleep(50 * time.Millisecond)
	if e.model.total() != 0 {
		t.Fatal("claimed without the lock")
	}
	e.s.SetLockHeld(true)
	waitFor(t, "job after the lock came back", func() bool { return e.rec.finished("j") })
}

type panicky struct{ *recorder }

func (p panicky) SentenceDone(Event) { panic("observer bug") }

func TestPanicInObserverDoesNotStopWorkers(t *testing.T) {
	e := newEnv(t, 1, Config{RetryBase: time.Millisecond, PollInterval: 5 * time.Millisecond}, nil)
	e.s.Observer = panicky{e.rec}
	e.start(t)
	job(t, e.st, "j", "fake-a", store.PriorityPrepare, 3)
	waitFor(t, "job despite panics", func() bool { return e.rec.finished("j") })
	e.stop()
	for _, s := range sentencesOf(t, e.st, "j", 0) {
		if s.Status != "done" || s.Attempts != 1 {
			t.Fatalf("sentence %+v", s.Status)
		}
	}
}
