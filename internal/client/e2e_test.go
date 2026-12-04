package client

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/scheduler"
	"github.com/RazvanPRA/text-to-speech-GO/internal/server"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// stack is one "server process": hub, scheduler and HTTP on a fixed address,
// over a database and audio folder that survive it.
type stack struct {
	srv  *http.Server
	hub  *server.Hub
	stop func()
}

func startStack(t *testing.T, pool *pgxpool.Pool, addr, audioDir string, logs *lockedBuffer) *stack {
	t.Helper()
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st := pgstore.New(pool)
	m := fake.New(fake.Options{MsPerRune: 2, MinMs: 20, Delay: 8 * time.Millisecond})
	reg := engine.NewRegistry()
	if err := reg.Register(engine.Spec{ID: "fake-model", Kind: engine.KindFake, App: "fake", Rev: "1",
		Voices: m.Voices(), Instances: 2, New: func() (engine.Model, error) { return m, nil }}); err != nil {
		t.Fatal(err)
	}
	as := &audiostore.Store{Dir: audioDir, Index: st, Encoder: audio.Encoder{TempDir: audioDir}, PeakDB: -1, Locks: keylock.New()}
	lim := config.Default().Limits
	hub := server.NewHub(server.HubOptions{
		Store: st, Audio: as, Models: reg, Format: audio.FormatPCM16, Limits: lim, Version: "e2e", Log: log,
		Server: config.Server{HelloTimeout: 5 * time.Second, PingInterval: time.Minute, WriteTimeout: 5 * time.Second,
			ProgressEvery: 100 * time.Millisecond, SweepEvery: 200 * time.Millisecond},
	})
	sched := &scheduler.Scheduler{
		Store: st, Engines: reg, Audio: as, Format: audio.FormatPCM16, Observer: hub, Log: log,
		Config: scheduler.Config{MaxAttempts: 3, RetryBase: 10 * time.Millisecond, PollInterval: 20 * time.Millisecond, SynthTimeout: 10 * time.Second},
	}
	var ln net.Listener
	var err error
	for range 50 { // the previous "process" just released the port
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: server.NewHandler(server.Options{Version: "e2e", Hub: hub}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	ctx, cancel := context.WithCancel(context.Background())
	schedDone := make(chan struct{})
	go func() { defer close(schedDone); _ = sched.Run(ctx) }()
	s := &stack{srv: srv, hub: hub}
	var once sync.Once
	s.stop = func() {
		once.Do(func() {
			_ = srv.Close() // drop the listener first, as a dying process does
			hub.Close()
			cancel()
			<-schedDone
			_ = reg.Close()
		})
	}
	t.Cleanup(s.stop)
	return s
}

// TestClientGetsEveryChapterAcrossRestarts is S6's "done when": the client
// receives every chapter although the client is killed before an ack and
// the server is restarted twice, once while the client is connected.
func TestClientGetsEveryChapterAcrossRestarts(t *testing.T) {
	pool := dbtest.New(t, false)
	ctx := context.Background()
	st := pgstore.New(pool)
	tok, hash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	dev, err := st.CreateDevice(ctx, "e2e", hash)
	if err != nil {
		t.Fatal(err)
	}
	audioDir, outDir := t.TempDir(), t.TempDir()
	logs := &lockedBuffer{}

	// 6 chapters of 8 sentences; one sentence repeats (one shared file).
	var book [][]string
	for ch := range 6 {
		var texts []string
		for i := range 8 {
			texts = append(texts, fmt.Sprintf("Chapter %d, sentence %d: the quick brown fox.", ch, i))
		}
		book = append(book, texts)
	}
	book[5][7] = book[0][0]

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	url := "ws://" + addr + "/v1/ws"
	opts := func() Options {
		return Options{URL: url, Token: tok, BookID: "1b4e28ba-2fa1-11d2-883f-0016d3cca427", Model: "fake", Voice: "fake-a",
			Lang: "en-US", Chapters: book, OutDir: outDir, MinBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond}
	}

	// Server 1, client 1: the client "crashes" after storing its first
	// chapter, before acking it.
	srv1 := startStack(t, pool, addr, audioDir, logs)
	crash := errors.New("simulated client crash")
	o := opts()
	o.BeforeAck = func(int) error { return crash }
	if _, err := Run(ctx, o); !errors.Is(err, crash) {
		t.Fatalf("client 1: %v", err)
	}
	// Server 1 dies mid-job.
	srv1.stop()
	j, err := st.GetJob(ctx, mustJobID(t, outDir, o.BookID))
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != store.JobQueued {
		t.Logf("job already %s when server 1 stopped (%d/%d)", j.Status, j.Done, j.Total)
	}

	// Server 2, client 2 (state from the output folder). Server 2 is
	// replaced by server 3 while client 2 is connected.
	srv2 := startStack(t, pool, addr, audioDir, logs)
	var acks atomic.Int32
	restarted := make(chan struct{})
	o = opts()
	o.BeforeAck = func(int) error {
		if acks.Add(1) == 2 {
			go func() {
				srv2.stop()
				startStack(t, pool, addr, audioDir, logs)
				close(restarted)
			}()
		}
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, err := Run(rctx, o)
	if err != nil {
		t.Fatalf("client 2: %v\nlogs:\n%s", err, tail(logs.String(), 40))
	}
	select {
	case <-restarted:
	case <-time.After(10 * time.Second):
		t.Fatal("server 3 never started")
	}
	if res.Reconnect == 0 {
		t.Errorf("client 2 never had to reconnect (acks %d)", acks.Load())
	}

	// Every sentence has its file, named as AudioCache names it.
	want := map[string]bool{}
	for _, texts := range book {
		for _, s := range texts {
			h := store.TextSHA1(s)
			want[hex.EncodeToString(h[:])] = true
		}
	}
	dir := filepath.Join(outDir, o.BookID, "fake-fake-a")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		sha, ms, ok := strings.Cut(strings.TrimSuffix(name, ".pcm"), "_")
		if !ok || !strings.HasSuffix(name, ".pcm") || ms == "" || got[sha] {
			t.Fatalf("unexpected file %s", name)
		}
		got[sha] = true
	}
	if len(got) != len(want) || len(want) != 47 {
		t.Fatalf("%d files for %d distinct sentences", len(got), len(want))
	}
	for sha := range want {
		if !got[sha] {
			t.Fatalf("missing audio for sha1 %s", sha)
		}
	}

	// The server agrees: everything delivered, no text left.
	chs, err := st.ListChapters(ctx, res.JobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chs {
		if c.Status != store.ChapterDelivered {
			t.Fatalf("chapter %d is %s", c.Idx, c.Status)
		}
	}
	if refs, _ := st.UndeliveredChapters(ctx, dev.ID); len(refs) != 0 {
		t.Fatalf("undelivered: %+v", refs)
	}
	var withText int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM sentences WHERE text IS NOT NULL").Scan(&withText); err != nil {
		t.Fatal(err)
	}
	if withText != 0 {
		t.Fatalf("%d sentences still hold text", withText)
	}
	if strings.Contains(logs.String(), "quick brown fox") {
		t.Fatal("server logs contain sentence text")
	}

	// A third client run finds the job finished at once.
	o = opts()
	res, err = Run(ctx, o)
	if err != nil || res.Frames != 0 {
		t.Fatalf("rerun after completion: %+v %v", res, err)
	}
}

func mustJobID(t *testing.T, out, bookID string) string {
	t.Helper()
	st, err := loadState(filepath.Join(out, safe(bookID)))
	if err != nil || st.JobID == "" {
		t.Fatalf("state: %+v %v", st, err)
	}
	return st.JobID
}

func tail(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
