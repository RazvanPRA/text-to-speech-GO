package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Options configures Run.
type Options struct {
	URL      string // ws://host:7878/v1/ws
	Token    string
	BookID   string
	Model    string // id or app name
	Voice    string // "" = the model's first voice
	Lang     string
	Priority string
	Chapters [][]string
	OutDir   string
	Log      *slog.Logger
	Status   io.Writer // human progress lines; nil = none

	MinBackoff, MaxBackoff time.Duration // reconnect delay; defaults 200ms and 5s

	// BeforeAck runs after a chapter's files are stored and before its ack.
	// A non-nil error stops Run (tests use it to "crash" the client).
	BeforeAck func(chapter int) error
}

// Result summarizes a finished job.
type Result struct {
	JobID     string
	Dir       string // where the audio is
	Chapters  int
	Frames    int // files written this run (resends included)
	Errors    int // sentence.error received this run
	Reconnect int
}

// state is persisted in <out>/<bookId>/.abv-job so a restarted client finds
// its job again. Acked chapters are recorded before the ack is sent.
type state struct {
	JobID    string `json:"jobId"`
	Accepted bool   `json:"accepted"`
	Acked    []int  `json:"acked"`
}

// ErrFatal wraps errors that retrying cannot fix (bad token, refused job).
var ErrFatal = errors.New("client: fatal")

const stateFile = ".abv-job"

// Run submits the book (once) and receives every chapter, reconnecting with
// backoff until the job is fully delivered, ctx ends or a fatal error occurs.
func Run(ctx context.Context, o Options) (Result, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = 200 * time.Millisecond
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 5 * time.Second
	}
	if o.Status == nil {
		o.Status = io.Discard
	}
	if o.BookID == "" || strings.ContainsAny(o.BookID, `/\`) || o.BookID == "." || o.BookID == ".." {
		return Result{}, fmt.Errorf("%w: bad book id", ErrFatal)
	}
	bookDir := filepath.Join(o.OutDir, safe(o.BookID))
	if err := os.MkdirAll(bookDir, 0o750); err != nil {
		return Result{}, err
	}
	st, err := loadState(bookDir)
	if err != nil {
		return Result{}, err
	}
	if st.JobID == "" {
		st.JobID = newUUID()
		if err := st.save(bookDir); err != nil {
			return Result{}, err
		}
	}
	r := &runner{o: o, st: st, bookDir: bookDir, res: Result{JobID: st.JobID, Chapters: len(o.Chapters)}}
	backoff := o.MinBackoff
	for {
		done, err := r.session(ctx)
		if done {
			return r.res, nil
		}
		if errors.Is(err, ErrFatal) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return r.res, ctx.Err()
			}
			return r.res, err
		}
		if r.progressed {
			backoff = o.MinBackoff
		}
		o.Log.Warn("connection lost, reconnecting", "in", backoff, "err", err)
		fmt.Fprintf(o.Status, "connection lost (%v), retrying in %s\n", err, backoff)
		select {
		case <-ctx.Done():
			return r.res, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, o.MaxBackoff)
		r.res.Reconnect++
	}
}

type runner struct {
	o          Options
	st         state
	bookDir    string
	dir        string // audio folder, known after welcome
	res        Result
	progressed bool // the last session received something
}

// session runs one connection. It reports done when the job is delivered.
func (r *runner) session(ctx context.Context) (bool, error) {
	r.progressed = false
	// The token also goes on the upgrade, so the server's shared per-IP
	// limit never refuses this device (docs/protocol.md); hello carries it too.
	ws, res, err := websocket.Dial(ctx, r.o.URL, &websocket.DialOptions{
		CompressionMode: websocket.CompressionDisabled,
		HTTPHeader:      http.Header{"Authorization": {"Bearer " + r.o.Token}},
	})
	if res != nil && res.Body != nil {
		_ = res.Body.Close()
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(64 << 20)
	c := &session{r: r, ws: ws, ctx: ctx}
	if err := c.send(protocol.Hello{Token: r.o.Token, DeviceID: "abook-voice-client", Client: "abook-voice-client/1",
		Protocol: protocol.Version, Formats: []string{"aac", "pcm16"}}); err != nil {
		return false, err
	}
	return c.loop()
}

type session struct {
	r   *runner
	ws  *websocket.Conn
	ctx context.Context
	cur *chapterRecv
}

type chapterRecv struct {
	chapter  int
	expected int
	items    int
}

func (c *session) send(m protocol.Message) error {
	b, err := protocol.Encode(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

func (c *session) loop() (bool, error) {
	r := c.r
	welcomed := false
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return false, err
		}
		r.progressed = true
		if typ == websocket.MessageBinary {
			if err := c.onFrame(data); err != nil {
				return false, err
			}
			continue
		}
		m, err := protocol.Decode(data)
		if err != nil {
			return false, fmt.Errorf("%w: undecodable server message", ErrFatal)
		}
		if !welcomed {
			w, ok := m.(protocol.Welcome)
			if !ok {
				if e, isErr := m.(protocol.Error); isErr {
					return false, fmt.Errorf("%w: %s: %s", ErrFatal, e.Code, e.Message)
				}
				return false, fmt.Errorf("%w: expected welcome", ErrFatal)
			}
			welcomed = true
			done, err := c.onWelcome(w)
			if done || err != nil {
				return done, err
			}
			continue
		}
		done, err := c.onMessage(m)
		if done || err != nil {
			return done, err
		}
	}
}

func (c *session) onWelcome(w protocol.Welcome) (bool, error) {
	r := c.r
	var model *protocol.Model
	for i := range w.Models {
		if w.Models[i].ID == r.o.Model || w.Models[i].App == r.o.Model {
			model = &w.Models[i]
			break
		}
	}
	if model == nil {
		return false, fmt.Errorf("%w: the server does not run model %q", ErrFatal, r.o.Model)
	}
	voice := r.o.Voice
	if voice == "" && len(model.Voices) > 0 {
		voice = model.Voices[0].Key
	}
	folder := model.App
	if folder == "" {
		folder = model.ID
	}
	r.dir = filepath.Join(r.bookDir, safe(folder)+"-"+safe(voice))
	r.res.Dir = r.dir
	if err := os.MkdirAll(r.dir, 0o750); err != nil {
		return false, err
	}
	var job *protocol.JobState
	for i := range w.Jobs {
		if w.Jobs[i].JobID == r.st.JobID {
			job = &w.Jobs[i]
		}
	}
	switch {
	case job == nil && r.st.Accepted:
		if r.complete() {
			return true, nil
		}
		return false, fmt.Errorf("%w: job %s is no longer on the server", ErrFatal, r.st.JobID)
	case job == nil || job.Status == string(store.JobOpen):
		fmt.Fprintf(r.o.Status, "submitting job %s: %d chapters\n", r.st.JobID, len(r.o.Chapters))
		return false, c.submit(voice)
	default:
		fmt.Fprintf(r.o.Status, "resuming job %s: %d/%d sentences, %d chapters waiting\n",
			r.st.JobID, job.Done, job.Total, len(job.UndeliveredChapters))
		return false, nil
	}
}

func (c *session) submit(voice string) error {
	r := c.r
	if err := c.send(protocol.JobOpen{JobID: r.st.JobID, BookID: r.o.BookID, Model: r.o.Model, Voice: voice,
		Lang: r.o.Lang, Priority: r.o.Priority, ChapterCount: len(r.o.Chapters)}); err != nil {
		return err
	}
	for ch, texts := range r.o.Chapters {
		ss := make([]protocol.Sentence, len(texts))
		for i, t := range texts {
			ss[i] = protocol.Sentence{Idx: i, Text: t}
		}
		if err := c.send(protocol.JobChapter{JobID: r.st.JobID, Chapter: ch, Sentences: ss}); err != nil {
			return err
		}
	}
	return c.send(protocol.JobClose{JobID: r.st.JobID})
}

func (c *session) onMessage(m protocol.Message) (bool, error) {
	r := c.r
	switch m := m.(type) {
	case protocol.Error:
		if m.Code == protocol.CodeInternal { // a server-side hiccup: reconnect and resend
			return false, fmt.Errorf("server error: %s", m.Message)
		}
		return false, fmt.Errorf("%w: %s: %s", ErrFatal, m.Code, m.Message)
	case protocol.JobAccepted:
		if m.JobID == r.st.JobID && !r.st.Accepted {
			r.st.Accepted = true
			if err := r.st.save(r.bookDir); err != nil {
				return false, err
			}
			fmt.Fprintf(r.o.Status, "job accepted: %d sentences\n", m.Total)
		}
		if m.JobID == r.st.JobID && r.complete() { // delivered before a crash lost "accepted"
			return true, nil
		}
	case protocol.JobProgress:
		if m.JobID == r.st.JobID {
			r.o.Log.Debug("progress", "done", m.Done, "total", m.Total, "rtf", m.RTF)
		}
	case protocol.JobDone:
		if m.JobID == r.st.JobID {
			fmt.Fprintln(r.o.Status, "synthesis finished")
		}
	case protocol.ChapterBegin:
		if c.cur != nil {
			return false, fmt.Errorf("%w: chapter.begin inside a chapter", ErrFatal)
		}
		if m.JobID != r.st.JobID {
			return false, fmt.Errorf("%w: the server pushes another job (%s); one client per device", ErrFatal, m.JobID)
		}
		if m.Chapter < 0 || m.Chapter >= len(r.o.Chapters) || m.Sentences != len(r.o.Chapters[m.Chapter]) {
			return false, fmt.Errorf("%w: chapter %d does not match the book", ErrFatal, m.Chapter)
		}
		c.cur = &chapterRecv{chapter: m.Chapter, expected: m.Sentences}
	case protocol.SentenceError:
		if c.cur == nil || m.Chapter != c.cur.chapter {
			return false, fmt.Errorf("%w: sentence.error outside its chapter", ErrFatal)
		}
		c.cur.items++
		r.res.Errors++
		r.o.Log.Warn("sentence failed", "chapter", m.Chapter, "idx", m.Idx, "code", m.Code)
	case protocol.ChapterEnd:
		return c.onChapterEnd(m)
	}
	return false, nil
}

func (c *session) onFrame(data []byte) error {
	r := c.r
	f, err := protocol.DecodeFrame(data)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFatal, err)
	}
	if c.cur == nil || f.JobID != r.st.JobID || int(f.Chapter) != c.cur.chapter {
		return fmt.Errorf("%w: frame outside its chapter", ErrFatal)
	}
	texts := r.o.Chapters[c.cur.chapter]
	if int(f.Idx) >= len(texts) {
		return fmt.Errorf("%w: chapter %d has no sentence %d", ErrFatal, f.Chapter, f.Idx)
	}
	if store.TextSHA1(texts[f.Idx]) != f.TextSHA1 { // the texts differ: skip it, the chapter is still acked
		r.o.Log.Warn("textSha1 mismatch, frame skipped", "chapter", f.Chapter, "idx", f.Idx)
		c.cur.items++
		r.res.Errors++
		return nil
	}
	ext := ".m4a"
	if f.Format == protocol.FormatPCM16 {
		ext = ".pcm"
	}
	name := hex.EncodeToString(f.TextSHA1[:]) + "_" + strconv.FormatUint(uint64(f.DurationMs), 10) + ext
	if err := writeAtomic(filepath.Join(r.dir, name), f.Data); err != nil {
		return err
	}
	c.cur.items++
	r.res.Frames++
	return nil
}

func (c *session) onChapterEnd(m protocol.ChapterEnd) (bool, error) {
	r := c.r
	if c.cur == nil || m.Chapter != c.cur.chapter || c.cur.items != c.cur.expected {
		return false, fmt.Errorf("%w: chapter %d ended incomplete", ErrFatal, m.Chapter)
	}
	c.cur = nil
	if err := syncDir(r.dir); err != nil {
		return false, err
	}
	if r.o.BeforeAck != nil {
		if err := r.o.BeforeAck(m.Chapter); err != nil {
			return false, fmt.Errorf("%w: %w", ErrFatal, err)
		}
	}
	if !slices.Contains(r.st.Acked, m.Chapter) {
		r.st.Acked = append(r.st.Acked, m.Chapter)
		slices.Sort(r.st.Acked)
		if err := r.st.save(r.bookDir); err != nil {
			return false, err
		}
	}
	if err := c.send(protocol.ChapterAck{JobID: m.JobID, Chapter: m.Chapter}); err != nil {
		return false, err
	}
	fmt.Fprintf(r.o.Status, "chapter %d stored (%s, %d frames, %d failed) - %d/%d chapters\n",
		m.Chapter, m.Status, m.Frames, m.Failed, len(r.st.Acked), len(r.o.Chapters))
	if r.complete() {
		_ = c.ws.Close(websocket.StatusNormalClosure, "done")
		return true, nil
	}
	return false, nil
}

// complete: every chapter is stored and acked.
func (r *runner) complete() bool { return len(r.st.Acked) == len(r.o.Chapters) }

// ---- files ----

func loadState(dir string) (state, error) {
	var st state
	b, err := os.ReadFile(filepath.Join(dir, stateFile)) //nolint:gosec // our own file
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%s: %w", stateFile, err)
	}
	return st, nil
}

func (st state) save(dir string) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, stateFile), b)
}

// writeAtomic writes through <name>.part, fsync and rename, as AudioCache does.
func writeAtomic(path string, data []byte) error {
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".part"
	if filepath.Base(path) == stateFile {
		tmp = path + ".part"
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // our output dir
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // our output dir
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// safe mirrors AudioCache.safe (a Kotlin Regex over UTF-16): every UTF-16
// unit outside [A-Za-z0-9_-] becomes '_', so a character beyond the BMP
// gives two.
func safe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case r >= 0x10000:
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
