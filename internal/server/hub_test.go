package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/scheduler"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

// ---- harness ----

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// hooked is the fake engine with a hook that can fail or block a text.
type hooked struct {
	*fake.Model
	hook func(ctx context.Context, text string) error
}

func (m *hooked) Synthesize(ctx context.Context, r engine.Request) (engine.Audio, error) {
	if m.hook != nil {
		if err := m.hook(ctx, r.Text); err != nil {
			return engine.Audio{}, err
		}
	}
	return m.Model.Synthesize(ctx, r)
}

// Job ids are UUIDs (protocol.ValidJobID).
const (
	job1  = "6f1c2d3e-4a5b-4c6d-8e7f-000000000001"
	jobA  = "6f1c2d3e-4a5b-4c6d-8e7f-00000000000a"
	jobJ  = "6f1c2d3e-4a5b-4c6d-8e7f-0000000000aa"
	jobJ2 = "6f1c2d3e-4a5b-4c6d-8e7f-0000000000ab"
)

type hubEnv struct {
	st   *memstore.Store
	hub  *Hub
	srv  *httptest.Server
	url  string
	logs *safeBuffer
	reg  *engine.Registry
}

type envOpt func(*config.Limits, *config.Server, *hooked)

// failText makes sentences containing "FAIL" fail for good (empty_text).
func failText(_ *config.Limits, _ *config.Server, m *hooked) {
	m.hook = func(_ context.Context, text string) error {
		if strings.Contains(text, "FAIL") {
			return engine.ErrEmptyText
		}
		return nil
	}
}

func newHubEnv(t *testing.T, opts ...envOpt) *hubEnv {
	t.Helper()
	lim := config.Default().Limits
	srvCfg := config.Server{
		HelloTimeout: 2 * time.Second, PingInterval: time.Minute, WriteTimeout: 5 * time.Second,
		ProgressEvery: 50 * time.Millisecond, SweepEvery: time.Hour, // events, not the sweep, drive pushes
	}
	m := &hooked{Model: fake.New(fake.Options{MsPerRune: 2, MinMs: 20})}
	for _, o := range opts {
		o(&lim, &srvCfg, m)
	}
	st := memstore.New(nil)
	reg := engine.NewRegistry()
	if err := reg.Register(engine.Spec{
		ID: "fake-model", Kind: engine.KindFake, App: "fake", Rev: "1", Voices: m.Voices(), Instances: 2,
		New: func() (engine.Model, error) { return m, nil },
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	as := &audiostore.Store{Dir: dir, Index: st, Encoder: audio.Encoder{TempDir: dir}, PeakDB: -1, Locks: keylock.New()}
	logs := &safeBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hub := NewHub(HubOptions{
		Store: st, Audio: as, Models: reg, Format: audio.FormatPCM16,
		Limits: lim, Server: srvCfg, Version: "test", Log: log,
	})
	sched := &scheduler.Scheduler{
		Store: st, Engines: reg, Audio: as, Format: audio.FormatPCM16,
		Config:   scheduler.Config{MaxAttempts: 2, RetryBase: 10 * time.Millisecond, PollInterval: time.Hour, SynthTimeout: 5 * time.Second},
		Observer: hub, Log: log,
	}
	st.OnNotify(sched.Notify)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sched.Run(ctx) }()
	srv := httptest.NewServer(NewHandler(Options{Version: "test", Hub: hub}))
	e := &hubEnv{st: st, hub: hub, srv: srv, url: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ws", logs: logs, reg: reg}
	t.Cleanup(func() {
		hub.Close()
		srv.Close()
		cancel()
		<-done
		_ = reg.Close()
	})
	return e
}

func (e *hubEnv) device(t *testing.T, name string) (store.Device, string) {
	t.Helper()
	tok, hash, err := auth.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.st.CreateDevice(context.Background(), name, hash)
	if err != nil {
		t.Fatal(err)
	}
	return d, tok
}

type wsClient struct {
	t       *testing.T
	ws      *websocket.Conn
	in      chan item
	lastErr error // the read error that ended the connection
}

func (e *hubEnv) dial(t *testing.T) *wsClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, e.url, nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(64 << 20)
	c := &wsClient{t: t, ws: ws, in: make(chan item, 1024)}
	go c.reader()
	t.Cleanup(func() { _ = ws.CloseNow() })
	return c
}

// connect dials and completes hello; it returns the welcome.
func (e *hubEnv) connect(t *testing.T, token string) (*wsClient, protocol.Welcome) {
	t.Helper()
	c := e.dial(t)
	c.send(protocol.Hello{Token: token, DeviceID: "test", Client: "hub-test", Protocol: 1, Formats: []string{"aac", "pcm16"}})
	w, ok := c.next(5 * time.Second).(protocol.Welcome)
	if !ok {
		t.Fatal("no welcome")
	}
	return c, w
}

func (c *wsClient) send(m protocol.Message) {
	c.t.Helper()
	b, err := protocol.Encode(m)
	if err != nil {
		c.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
}

// next returns the next message (protocol.Message or protocol.Frame), or
// nil on timeout. A read error fails the test unless it is a close.
func (c *wsClient) next(timeout time.Duration) any {
	c.t.Helper()
	v, err := c.read(timeout)
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	return v
}

var errTimeout = errors.New("timeout")

type item struct {
	v   any
	err error
}

// reader runs for the life of the connection: a Read whose context expires
// would close the socket, so timeouts are applied on the channel instead.
func (c *wsClient) reader() {
	defer close(c.in)
	for {
		typ, data, err := c.ws.Read(context.Background())
		if err != nil {
			c.in <- item{err: err}
			return
		}
		var it item
		if typ == websocket.MessageBinary {
			f, err := protocol.DecodeFrame(data)
			it = item{v: f, err: err}
		} else {
			it.v, it.err = protocol.Decode(data)
		}
		c.in <- it
	}
}

func (c *wsClient) read(timeout time.Duration) (any, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case it, ok := <-c.in:
		if !ok {
			return nil, c.lastErr
		}
		if it.err != nil {
			if c.lastErr == nil {
				c.lastErr = it.err
			}
		}
		return it.v, it.err
	case <-t.C:
		return nil, errTimeout
	}
}

// expectError reads until an error message arrives and returns it.
func (c *wsClient) expectError(code string) protocol.Error {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := c.read(time.Until(deadline))
		if err != nil {
			c.t.Fatalf("waiting for error %s: %v", code, err)
		}
		if e, ok := v.(protocol.Error); ok {
			if e.Code != code {
				c.t.Fatalf("error %q (%s), want %q", e.Code, e.Message, code)
			}
			return e
		}
	}
	c.t.Fatalf("no error %s", code)
	return protocol.Error{}
}

// expectClosed checks the server closed the socket with status.
func (c *wsClient) expectClosed(status websocket.StatusCode) {
	c.t.Helper()
	for {
		_, err := c.read(5 * time.Second)
		if err == nil {
			continue
		}
		if got := websocket.CloseStatus(err); got != status {
			c.t.Fatalf("closed with %v (%v), want %v", got, err, status)
		}
		return
	}
}

type gotChapter struct {
	begin  protocol.ChapterBegin
	frames []protocol.Frame
	errs   []protocol.SentenceError
	end    protocol.ChapterEnd
	order  []int // idx of every item in arrival order
}

// chapter reads one whole chapter push, collecting other messages into side.
func (c *wsClient) chapter(timeout time.Duration, side *[]any) (gotChapter, bool) {
	c.t.Helper()
	var g gotChapter
	in := false
	deadline := time.Now().Add(timeout)
	for {
		v, err := c.read(time.Until(deadline))
		if errors.Is(err, errTimeout) {
			if in {
				c.t.Fatal("chapter push cut short")
			}
			return g, false
		}
		if err != nil {
			c.t.Fatalf("read: %v", err)
		}
		switch m := v.(type) {
		case protocol.ChapterBegin:
			if in {
				c.t.Fatal("chapter.begin inside a chapter")
			}
			in, g.begin = true, m
		case protocol.Frame:
			if !in || m.JobID != g.begin.JobID || int(m.Chapter) != g.begin.Chapter {
				c.t.Fatalf("frame outside its chapter: %s/%d", m.JobID, m.Chapter)
			}
			g.frames = append(g.frames, m)
			g.order = append(g.order, int(m.Idx))
		case protocol.SentenceError:
			if !in || m.JobID != g.begin.JobID || m.Chapter != g.begin.Chapter {
				c.t.Fatal("sentence.error outside its chapter")
			}
			g.errs = append(g.errs, m)
			g.order = append(g.order, m.Idx)
		case protocol.ChapterEnd:
			if !in || m.JobID != g.begin.JobID || m.Chapter != g.begin.Chapter {
				c.t.Fatal("chapter.end without begin")
			}
			g.end = m
			return g, true
		default:
			if side != nil {
				*side = append(*side, v)
			}
		}
	}
}

func (c *wsClient) mustChapter(side *[]any) gotChapter {
	c.t.Helper()
	g, ok := c.chapter(10*time.Second, side)
	if !ok {
		c.t.Fatal("no chapter pushed")
	}
	return g
}

// submit sends a whole job; chapter c holds the given texts.
func (c *wsClient) submit(jobID string, chapters ...[]string) {
	c.t.Helper()
	c.send(protocol.JobOpen{JobID: jobID, BookID: "book-" + jobID, Model: "fake", Voice: "fake-a", Lang: "en-US",
		Priority: "prepare", ChapterCount: len(chapters)})
	for ch, texts := range chapters {
		ss := make([]protocol.Sentence, len(texts))
		for i, s := range texts {
			ss[i] = protocol.Sentence{Idx: i, Text: s}
		}
		c.send(protocol.JobChapter{JobID: jobID, Chapter: ch, Sentences: ss})
	}
	c.send(protocol.JobClose{JobID: jobID})
}

func (c *wsClient) expectAccepted(jobID string, total int) {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v := c.next(time.Until(deadline))
		switch m := v.(type) {
		case protocol.JobAccepted:
			if m.JobID != jobID || m.Total != total {
				c.t.Fatalf("accepted %+v, want %s/%d", m, jobID, total)
			}
			return
		case protocol.Error:
			c.t.Fatalf("error %+v", m)
		}
	}
	c.t.Fatal("no job.accepted")
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func chapterStatus(t *testing.T, st store.Store, job string, ch int) (store.Chapter, bool) {
	t.Helper()
	chs, err := st.ListChapters(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range chs {
		if c.Idx == ch {
			return c, true
		}
	}
	return store.Chapter{}, false
}

// ---- hello ----

func TestHelloErrors(t *testing.T) {
	e := newHubEnv(t, func(_ *config.Limits, s *config.Server, _ *hooked) { s.HelloTimeout = 150 * time.Millisecond })
	_, tok := e.device(t, "phone")
	cases := []struct {
		name string
		send protocol.Message
		code string
	}{
		{"timeout", nil, protocol.CodeHelloTimeout},
		{"not hello", protocol.JobCancel{JobID: "x"}, protocol.CodeBadHello},
		{"wrong token", protocol.Hello{Token: "nope", Protocol: 1, Formats: []string{"pcm16"}}, protocol.CodeUnauthorized},
		{"protocol", protocol.Hello{Token: tok, Protocol: 2, Formats: []string{"pcm16"}}, protocol.CodeUnsupportedProtocol},
		{"format", protocol.Hello{Token: tok, Protocol: 1, Formats: []string{"aac"}}, protocol.CodeUnsupportedFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := e.dial(t)
			if tc.send != nil {
				c.send(tc.send)
			}
			c.expectError(tc.code)
			c.expectClosed(websocket.StatusPolicyViolation)
		})
	}
	// A binary first message is not a hello either.
	c := e.dial(t)
	_ = c.ws.Write(context.Background(), websocket.MessageBinary, []byte("ABK2"))
	c.expectError(protocol.CodeBadHello)
}

func TestWelcomeListsModelsAndLimits(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	_, w := e.connect(t, tok)
	if w.Protocol != 1 || w.Format != "pcm16" || w.ChaptersInFlight != 2 || w.Server != "abook-voice/test" {
		t.Fatalf("welcome %+v", w)
	}
	if len(w.Models) != 1 || w.Models[0].ID != "fake-model" || w.Models[0].App != "fake" || len(w.Models[0].Voices) != 2 {
		t.Fatalf("models %+v", w.Models)
	}
	if w.Limits.MaxSentenceChars != 400 || w.Limits.MaxActiveJobs != 4 || len(w.Jobs) != 0 {
		t.Fatalf("limits/jobs %+v %+v", w.Limits, w.Jobs)
	}
}

func TestReplacedAndBusy(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxConnections = 1 })
	_, tokA := e.device(t, "a")
	_, tokB := e.device(t, "b")
	first, _ := e.connect(t, tokA)
	second, _ := e.connect(t, tokA) // same device: replaces the first
	first.expectError(protocol.CodeReplaced)
	first.expectClosed(websocket.StatusPolicyViolation)

	other := e.dial(t)
	other.send(protocol.Hello{Token: tokB, Protocol: 1, Formats: []string{"pcm16"}})
	other.expectError(protocol.CodeBusy)

	// The replacing connection still works.
	second.send(protocol.JobCancel{JobID: "missing"})
	second.expectError(protocol.CodeNotFound)
}

// ---- jobs and push ----

func TestSubmitPushAckPurges(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	texts := [][]string{{"First sentence.", "Ăsta e al doilea, cu diacritice."}, {"Third one 😀."}}
	c.submit(job1, texts...)
	c.expectAccepted(job1, 3)

	var side []any
	got := map[int]gotChapter{}
	for range 2 {
		g := c.mustChapter(&side)
		got[g.begin.Chapter] = g
	}
	for ch, want := range texts {
		g := got[ch]
		if g.begin.Sentences != len(want) || len(g.frames) != len(want) || len(g.errs) != 0 ||
			g.end.Status != protocol.ChapterReady || g.end.Frames != len(want) || g.end.Failed != 0 {
			t.Fatalf("chapter %d: %+v", ch, g)
		}
		for i, f := range g.frames {
			if int(f.Idx) != i || f.TextSHA1 != store.TextSHA1(want[i]) || f.Format != protocol.FormatPCM16 || f.Rate != 24000 {
				t.Fatalf("chapter %d frame %d: idx %d sha1 %x format %d rate %d", ch, i, f.Idx, f.TextSHA1, f.Format, f.Rate)
			}
			if wantLen := int(f.DurationMs) * int(f.Rate) / 1000 * 2; len(f.Data) < wantLen || len(f.Data) > wantLen+int(f.Rate)/500 {
				t.Fatalf("pcm16 length %d for %d ms", len(f.Data), f.DurationMs)
			}
		}
	}
	for ch := range texts {
		c.send(protocol.ChapterAck{JobID: job1, Chapter: ch})
	}
	waitFor(t, "chapters delivered", func() bool {
		a, _ := chapterStatus(t, e.st, job1, 0)
		b, _ := chapterStatus(t, e.st, job1, 1)
		return a.Status == store.ChapterDelivered && b.Status == store.ChapterDelivered
	})
	for ch := range texts {
		ss, _ := e.st.ChapterSentences(context.Background(), job1, ch)
		for _, s := range ss {
			if s.HasText {
				t.Fatalf("text kept after ack: %d/%d", ch, s.Idx)
			}
		}
	}
	c.send(protocol.ChapterAck{JobID: job1, Chapter: 0}) // duplicate ack: nothing happens

	// job.done arrives (it may already be in side).
	done := false
	for _, v := range side {
		if d, ok := v.(protocol.JobDone); ok && d.JobID == job1 {
			done = true
		}
	}
	for !done {
		v := c.next(5 * time.Second)
		if d, ok := v.(protocol.JobDone); ok && d.JobID == job1 && d.Status == "done" {
			done = true
		}
	}
	for _, list := range texts {
		for _, s := range list {
			if strings.Contains(e.logs.String(), s) {
				t.Fatalf("logs contain sentence text")
			}
		}
	}
}

func TestFlowControlTwoChaptersInFlight(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(job1, []string{"a one."}, []string{"b two."}, []string{"c three."}, []string{"d four."})
	c.expectAccepted(job1, 4)
	waitFor(t, "all chapters ready", func() bool {
		refs, _ := e.st.UndeliveredChapters(context.Background(), mustDeviceID(t, e, tok))
		return len(refs) == 4
	})
	first := c.mustChapter(nil)
	second := c.mustChapter(nil)
	if _, ok := c.chapter(300*time.Millisecond, nil); ok {
		t.Fatal("a third chapter was pushed before any ack")
	}
	c.send(protocol.ChapterAck{JobID: job1, Chapter: first.begin.Chapter})
	third := c.mustChapter(nil)
	if _, ok := c.chapter(300*time.Millisecond, nil); ok {
		t.Fatal("pushed past the window after one ack")
	}
	c.send(protocol.ChapterAck{JobID: job1, Chapter: second.begin.Chapter})
	fourth := c.mustChapter(nil)
	seen := map[int]bool{first.begin.Chapter: true, second.begin.Chapter: true, third.begin.Chapter: true, fourth.begin.Chapter: true}
	if len(seen) != 4 {
		t.Fatalf("chapters pushed: %v", seen)
	}
}

func mustDeviceID(t *testing.T, e *hubEnv, tok string) string {
	t.Helper()
	d, err := auth.Authenticate(context.Background(), e.st, tok)
	if err != nil {
		t.Fatal(err)
	}
	return d.ID
}

func TestResendAfterReconnect(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(job1, []string{"one."}, []string{"two."})
	c.expectAccepted(job1, 2)
	g := c.mustChapter(nil)
	c.mustChapter(nil)
	c.send(protocol.ChapterAck{JobID: job1, Chapter: g.begin.Chapter})
	waitFor(t, "ack recorded", func() bool {
		ch, _ := chapterStatus(t, e.st, job1, g.begin.Chapter)
		return ch.Status == store.ChapterDelivered
	})
	_ = c.ws.Close(websocket.StatusNormalClosure, "bye")

	c2, w := e.connect(t, tok)
	unacked := 1 - g.begin.Chapter
	if len(w.Jobs) != 1 || w.Jobs[0].JobID != job1 || w.Jobs[0].Status != "done" ||
		len(w.Jobs[0].UndeliveredChapters) != 1 || w.Jobs[0].UndeliveredChapters[0] != unacked {
		t.Fatalf("welcome jobs %+v", w.Jobs)
	}
	again := c2.mustChapter(nil)
	if again.begin.Chapter != unacked || len(again.frames) != 1 {
		t.Fatalf("resent %+v", again)
	}
	if _, ok := c2.chapter(300*time.Millisecond, nil); ok {
		t.Fatal("an acked chapter was resent")
	}
	c2.send(protocol.ChapterAck{JobID: job1, Chapter: unacked})
	waitFor(t, "all delivered", func() bool {
		refs, _ := e.st.UndeliveredChapters(context.Background(), mustDeviceID(t, e, tok))
		return len(refs) == 0
	})
	_ = c2.ws.Close(websocket.StatusNormalClosure, "bye")
	_, w = e.connect(t, tok)
	if len(w.Jobs) != 0 {
		t.Fatalf("finished job still listed: %+v", w.Jobs)
	}
}

func TestFailedSentencesAndChapters(t *testing.T) {
	e := newHubEnv(t, failText)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(job1, []string{"Good one.", "FAIL here."}, []string{"FAIL all."})
	c.expectAccepted(job1, 3)
	got := map[int]gotChapter{}
	for range 2 {
		g := c.mustChapter(nil)
		got[g.begin.Chapter] = g
	}
	mixed := got[0]
	if mixed.end.Status != protocol.ChapterReady || len(mixed.frames) != 1 || len(mixed.errs) != 1 ||
		mixed.errs[0].Idx != 1 || mixed.errs[0].Code != "empty_text" || fmt.Sprint(mixed.order) != "[0 1]" {
		t.Fatalf("mixed chapter %+v", mixed)
	}
	failed := got[1]
	if failed.end.Status != protocol.ChapterFailed || len(failed.frames) != 0 || len(failed.errs) != 1 || failed.end.Failed != 1 {
		t.Fatalf("failed chapter %+v", failed)
	}
	c.send(protocol.ChapterAck{JobID: job1, Chapter: 1})
	waitFor(t, "failed chapter acked", func() bool {
		ch, _ := chapterStatus(t, e.st, job1, 1)
		return ch.Status == store.ChapterFailed && ch.DeliveredAt != nil
	})
}

func TestOwnershipAndUnknownJobs(t *testing.T) {
	e := newHubEnv(t)
	_, tokA := e.device(t, "a")
	_, tokB := e.device(t, "b")
	a, _ := e.connect(t, tokA)
	a.submit(jobA, []string{"mine."})
	a.expectAccepted(jobA, 1)
	a.mustChapter(nil)

	b, _ := e.connect(t, tokB)
	b.send(protocol.ChapterAck{JobID: jobA, Chapter: 0})
	b.expectError(protocol.CodeNotFound)
	b.send(protocol.JobCancel{JobID: jobA})
	b.expectError(protocol.CodeNotFound)
	b.send(protocol.JobPriority{JobID: jobA, Chapter: 0, Priority: "now"})
	b.expectError(protocol.CodeNotFound)
	b.submit(jobA, []string{"steal."})
	b.expectError(protocol.CodeNotFound)

	ch, _ := chapterStatus(t, e.st, jobA, 0)
	j, _ := e.st.GetJob(context.Background(), jobA)
	if ch.Status != store.ChapterReady || j.Status == store.JobCancelled {
		t.Fatalf("device b changed device a's job: %+v %+v", ch, j)
	}
}

func TestJobOpenRefusals(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxActiveJobs = 1 })
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	open := protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "xtts", Voice: "", Lang: "en-US", ChapterCount: 1}
	c.send(open)
	c.expectError(protocol.CodeUnknownModel)
	open.Model, open.Voice = "fake", "nobody"
	c.send(open)
	c.expectError(protocol.CodeUnknownVoice)
	open.Voice, open.ChapterCount = "fake-b", 0
	c.send(open)
	c.expectError(protocol.CodeBadMessage)
	open.ChapterCount, open.Priority = 1, "urgent"
	c.send(open)
	c.expectError(protocol.CodeBadMessage)
	if _, err := e.st.GetJob(context.Background(), jobJ); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a refused job was created: %v", err)
	}
	// The model's id works as well as its app name, and the first job counts.
	open.Model, open.Priority = "fake-model", ""
	c.send(open)
	open.JobID = jobJ2
	c.send(open)
	c.expectError(protocol.CodeTooManyJobs)
	j, err := e.st.GetJob(context.Background(), jobJ)
	if err != nil || j.Model != "fake-model" || j.Voice != "fake-b" || j.Priority != store.PriorityPrepare {
		t.Fatalf("job %+v %v", j, err)
	}
}

func TestInvalidChapterCancelsJob(t *testing.T) {
	cases := map[string]func(c *wsClient){
		"gap": func(c *wsClient) {
			c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: "a."}, {Idx: 2, Text: "b."}}})
		},
		"chapter out of range": func(c *wsClient) {
			c.send(protocol.JobChapter{JobID: jobJ, Chapter: 2, Sentences: []protocol.Sentence{{Idx: 0, Text: "a."}}})
		},
		"too long": func(c *wsClient) {
			c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: strings.Repeat("x", 401)}}})
		},
		"too many sentences": func(c *wsClient) {
			c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: "a."}, {Idx: 1, Text: "b."}}})
			c.send(protocol.JobChapter{JobID: jobJ, Chapter: 1, Sentences: []protocol.Sentence{{Idx: 0, Text: "c."}, {Idx: 1, Text: "d."}}})
		},
	}
	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxJobSentences = 3 })
			_, tok := e.device(t, "phone")
			c, _ := e.connect(t, tok)
			c.send(protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 2})
			send(c)
			er := c.expectError(protocol.CodeInvalidJob)
			if er.JobID != jobJ || strings.Contains(er.Message, "xxx") {
				t.Fatalf("error %+v", er)
			}
			j, err := e.st.GetJob(context.Background(), jobJ)
			if err != nil || j.Status != store.JobCancelled {
				t.Fatalf("job %+v %v", j, err)
			}
		})
	}
}

func TestIdempotentResubmitAfterReconnect(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	// The first connection dies mid-upload.
	c.send(protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 2})
	c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: "one."}}})
	waitFor(t, "chapter stored", func() bool {
		ss, _ := e.st.ChapterSentences(context.Background(), jobJ, 0)
		return len(ss) == 1
	})
	_ = c.ws.Close(websocket.StatusNormalClosure, "lost")

	c2, w := e.connect(t, tok)
	if len(w.Jobs) != 1 || w.Jobs[0].Status != "open" {
		t.Fatalf("welcome %+v", w.Jobs)
	}
	c2.submit(jobJ, []string{"one."}, []string{"two."})
	c2.expectAccepted(jobJ, 2)
	c2.submit(jobJ, []string{"one."}, []string{"two."}) // after close: answered, not duplicated
	c2.expectAccepted(jobJ, 2)
	j, _ := e.st.GetJob(context.Background(), jobJ)
	if j.Total != 2 {
		t.Fatalf("total %d", j.Total)
	}
}

func TestEmptyJobIsDoneAtOnce(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(jobJ, []string{})
	c.expectAccepted(jobJ, 0)
	var side []any
	g := c.mustChapter(&side)
	if g.begin.Sentences != 0 || g.end.Status != protocol.ChapterReady {
		t.Fatalf("empty chapter %+v", g)
	}
	for {
		if len(side) > 0 {
			if d, ok := side[0].(protocol.JobDone); ok && d.JobID == jobJ {
				return
			}
			side = side[1:]
			continue
		}
		side = append(side, c.next(5*time.Second))
	}
}

func TestCancelStopsPush(t *testing.T) {
	gate := make(chan struct{})
	e := newHubEnv(t, func(_ *config.Limits, _ *config.Server, m *hooked) {
		m.hook = func(ctx context.Context, text string) error {
			if strings.HasPrefix(text, "slow") {
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
	})
	t.Cleanup(func() { close(gate) })
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(jobJ, []string{"fast."}, []string{"slow one."})
	c.expectAccepted(jobJ, 2)
	c.mustChapter(nil)
	c.send(protocol.JobCancel{JobID: jobJ})
	waitFor(t, "cancelled", func() bool {
		j, _ := e.st.GetJob(context.Background(), jobJ)
		return j.Status == store.JobCancelled
	})
	if _, ok := c.chapter(300*time.Millisecond, nil); ok {
		t.Fatal("pushed a chapter of a cancelled job")
	}
}

func TestPriorityMessage(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.send(protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 2})
	c.send(protocol.JobChapter{JobID: jobJ, Chapter: 1, Sentences: []protocol.Sentence{{Idx: 0, Text: "x."}}})
	c.send(protocol.JobPriority{JobID: jobJ, Chapter: 1, Priority: "later"})
	c.expectError(protocol.CodeBadMessage)
	c.send(protocol.JobPriority{JobID: jobJ, Chapter: 0, Priority: "now"}) // chapter 0 was never sent
	c.expectError(protocol.CodeNotFound)
	c.send(protocol.JobPriority{JobID: jobJ, Chapter: 1, Priority: "now"})
	waitFor(t, "boost", func() bool {
		ch, _ := chapterStatus(t, e.st, jobJ, 1)
		return ch.Boost != nil && *ch.Boost == store.PriorityNow
	})
}

func TestProgressIsThrottled(t *testing.T) {
	e := newHubEnv(t, func(_ *config.Limits, s *config.Server, _ *hooked) { s.ProgressEvery = time.Hour })
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	texts := make([]string, 30)
	for i := range texts {
		texts[i] = fmt.Sprintf("Sentence %d.", i)
	}
	c.submit(jobJ, texts)
	c.expectAccepted(jobJ, 30)
	var side []any
	c.mustChapter(&side)
	waitFor(t, "progress", func() bool {
		for _, v := range side {
			if p, ok := v.(protocol.JobProgress); ok && p.Done == 30 {
				return true
			}
		}
		if v, err := c.read(50 * time.Millisecond); err == nil {
			side = append(side, v)
		}
		return false
	})
	n := 0
	for _, v := range side {
		if p, ok := v.(protocol.JobProgress); ok {
			n++
			if p.Total != 30 || p.ChapterTotal != 30 || p.JobID != jobJ {
				t.Fatalf("progress %+v", p)
			}
		}
	}
	// With the ticker effectively off, only the chapter settling flushes.
	if n > 2 {
		t.Fatalf("%d progress messages for 30 sentences", n)
	}
}

func TestBadMessages(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	ctx := context.Background()
	_ = c.ws.Write(ctx, websocket.MessageText, []byte("{not json"))
	c.expectError(protocol.CodeBadMessage)
	_ = c.ws.Write(ctx, websocket.MessageText, []byte(`{"type":"what"}`))
	c.expectError(protocol.CodeBadMessage)
	_ = c.ws.Write(ctx, websocket.MessageBinary, []byte("x"))
	c.expectError(protocol.CodeBadMessage)
	c.send(protocol.Hello{Token: tok, Protocol: 1})
	c.expectError(protocol.CodeBadMessage)
	c.send(protocol.JobOpen{JobID: strings.Repeat("x", 256), BookID: "b", Model: "fake", ChapterCount: 1})
	c.expectError(protocol.CodeBadMessage)
}

func TestMessageTooBigCloses(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxMessageBytes = 1024 })
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	_ = c.ws.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("a"), 4096))
	c.expectClosed(websocket.StatusMessageTooBig)
}

func TestHubCloseSendsGoingAway(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	go e.hub.Close()
	c.expectClosed(websocket.StatusGoingAway)
}

func TestNoHubAnswers503(t *testing.T) {
	srv := httptest.NewServer(NewHandler(Options{Version: "t"}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws", nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err == nil || res == nil || res.StatusCode != 503 {
		t.Fatalf("got %v %v", res, err)
	}
}

func TestSentenceLimitSurvivesResendAndReconnect(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxJobSentences = 3 })
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.send(protocol.JobOpen{JobID: jobJ, BookID: "b", Model: "fake", Voice: "fake-a", ChapterCount: 3})
	c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: "a."}}})
	// A resend of chapter 0 with more sentences is ignored, not stored.
	c.send(protocol.JobChapter{JobID: jobJ, Chapter: 0, Sentences: []protocol.Sentence{{Idx: 0, Text: "a."}, {Idx: 1, Text: "b."}, {Idx: 2, Text: "c."}, {Idx: 3, Text: "d."}}})
	c.send(protocol.JobChapter{JobID: jobJ, Chapter: 1, Sentences: []protocol.Sentence{{Idx: 0, Text: "e."}}})
	waitFor(t, "two chapters", func() bool {
		chs, _ := e.st.ListChapters(context.Background(), jobJ)
		return len(chs) == 2
	})
	chs, _ := e.st.ListChapters(context.Background(), jobJ)
	if chs[0].SentenceCount != 1 {
		t.Fatalf("resend grew chapter 0: %+v", chs[0])
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "reconnect")
	// A new connection does not reset the count: 2 stored + 2 > 3.
	c2, _ := e.connect(t, tok)
	c2.send(protocol.JobChapter{JobID: jobJ, Chapter: 2, Sentences: []protocol.Sentence{{Idx: 0, Text: "f."}, {Idx: 1, Text: "g."}}})
	c2.expectError(protocol.CodeInvalidJob)
}

func TestOversizedHelloAndPreAuthCap(t *testing.T) {
	e := newHubEnv(t, func(l *config.Limits, _ *config.Server, _ *hooked) { l.MaxConnections = 1 })
	c := e.dial(t)
	_ = c.ws.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("a"), 8<<10))
	c.expectClosed(websocket.StatusMessageTooBig)

	// maxPending = 2*1+4 = 6 sockets may wait in hello; the 7th is refused.
	for range 6 {
		e.dial(t)
	}
	waitFor(t, "pending sockets", func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return e.hub.pending == 6
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, res, err := websocket.Dial(ctx, e.url, nil)
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err == nil || res == nil || res.StatusCode != 503 {
		t.Fatalf("7th pre-auth socket: %v %v", res, err)
	}
}

func TestAckAndIDBounds(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(jobJ, []string{"one."})
	c.expectAccepted(jobJ, 1)
	c.mustChapter(nil)
	c.send(protocol.ChapterAck{JobID: jobJ, Chapter: 4294967296}) // would wrap to 0 as int32
	c.expectError(protocol.CodeNotFound)
	c.send(protocol.JobPriority{JobID: jobJ, Chapter: -1, Priority: "now"})
	c.expectError(protocol.CodeNotFound)
	if ch, _ := chapterStatus(t, e.st, jobJ, 0); ch.Status != store.ChapterReady {
		t.Fatalf("out-of-range ack changed chapter 0: %s", ch.Status)
	}
	c.send(protocol.JobCancel{JobID: "bad\x00id"})
	c.expectError(protocol.CodeNotFound)
	if strings.Contains(e.logs.String(), "level=ERROR") {
		t.Fatalf("bad ids reached the database:\n%s", e.logs.String())
	}
}

func TestJobRoutesDroppedOnDisconnect(t *testing.T) {
	e := newHubEnv(t)
	_, tok := e.device(t, "phone")
	c, _ := e.connect(t, tok)
	c.submit(jobJ, []string{"one."})
	c.expectAccepted(jobJ, 1)
	c.send(protocol.JobCancel{JobID: jobJ2})
	c.expectError(protocol.CodeNotFound)
	_ = c.ws.Close(websocket.StatusNormalClosure, "bye")
	waitFor(t, "routes dropped", func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return len(e.hub.jobDevice) == 0 && len(e.hub.conns) == 0
	})
}
