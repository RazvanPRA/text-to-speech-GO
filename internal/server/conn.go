package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

type chapterRef struct {
	job     string
	chapter int
}

// conn is one authenticated device connection. The handler goroutine reads;
// a pusher goroutine sends chapters; a ticker goroutine sends progress,
// job.done and pings. coder/websocket allows concurrent writes, and only the
// pusher writes chapter frames, so chapters never interleave.
type conn struct {
	h      *Hub
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	log    *slog.Logger
	device store.Device

	kick  chan struct{} // wake the pusher (cap 1)
	flush chan struct{} // send pending progress now (cap 1)

	mu       sync.Mutex
	inFlight map[chapterRef]bool             // pushed, not acked
	progress map[string]protocol.JobProgress // pending, not yet sent
	jobsDone map[string]bool                 // job.done to send

	closeOnce sync.Once
	helloDone func() // leaves the hub's pending (pre-auth) count
}

func (c *conn) run() {
	defer c.cancel()
	if !c.hello() {
		return
	}
	defer c.h.unregister(c)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); c.pushLoop() }()
	go func() { defer wg.Done(); c.tickLoop() }()
	go func() { defer wg.Done(); c.pingLoop() }()
	c.readLoop()
	c.cancel()
	wg.Wait()
	c.log.Info("ws closed", "device", c.device.ID)
}

// hello authenticates the first message and sends welcome.
func (c *conn) hello() bool {
	// A Read whose context expires closes the socket at once, so the
	// deadline is a timer that writes the error while Read is waiting.
	timer := time.AfterFunc(c.h.o.Server.HelloTimeout, func() {
		c.fatal(protocol.CodeHelloTimeout, "no hello within the time limit")
	})
	typ, data, err := c.ws.Read(c.ctx)
	if !timer.Stop() {
		return false // timed out: fatal already closed the socket
	}
	if err != nil {
		_ = c.ws.CloseNow()
		return false
	}
	var m protocol.Message
	if typ == websocket.MessageText {
		m, err = protocol.Decode(data)
	}
	h, ok := m.(protocol.Hello)
	if typ != websocket.MessageText || err != nil || !ok {
		c.fatal(protocol.CodeBadHello, "the first message must be hello")
		return false
	}
	if h.Protocol != protocol.Version {
		c.fatal(protocol.CodeUnsupportedProtocol, "this server speaks protocol 1")
		return false
	}
	d, err := auth.Authenticate(c.ctx, c.h.o.Store, h.Token)
	if errors.Is(err, auth.ErrUnauthorized) {
		c.log.Warn("ws unauthorized")
		c.fatal(protocol.CodeUnauthorized, "unknown token")
		return false
	}
	if err != nil {
		c.log.Error("ws authenticate", "err", err)
		c.fatal(protocol.CodeInternal, "try again later")
		return false
	}
	if !slices.Contains(h.Formats, string(c.h.o.Format)) {
		c.fatal(protocol.CodeUnsupportedFormat, "this server sends "+string(c.h.o.Format))
		return false
	}
	c.device = d
	c.log = c.log.With("device", d.ID)
	old, err := c.h.register(c)
	if err != nil {
		c.fatal(protocol.CodeBusy, "too many connections")
		return false
	}
	c.helloDone()
	c.ws.SetReadLimit(int64(c.h.o.Limits.MaxMessageBytes))
	if old != nil {
		go old.shutdownWithError(protocol.CodeReplaced, "the device connected again")
	}
	w, err := c.welcome()
	if err == nil {
		err = c.send(w)
	}
	if err != nil {
		c.log.Error("ws welcome", "err", err)
		c.h.unregister(c)
		_ = c.ws.CloseNow()
		return false
	}
	c.log.Info("ws connected", "client", truncate(h.Client, 64), "jobs", len(w.Jobs))
	c.wake()
	return true
}

func (c *conn) welcome() (protocol.Welcome, error) {
	o := c.h.o
	w := protocol.Welcome{
		Server: "abook-voice/" + o.Version, Protocol: protocol.Version, Format: string(o.Format),
		ChaptersInFlight: o.Limits.ChaptersInFlight,
		Limits: protocol.Limits{
			MaxSentenceChars: o.Limits.MaxSentenceChars, MaxJobSentences: o.Limits.MaxJobSentences,
			MaxActiveJobs: o.Limits.MaxActiveJobs, MaxMessageBytes: o.Limits.MaxMessageBytes,
			MaxJobsPerHour: o.Limits.MaxJobsPerHour,
		},
		Models: protocolModels(o.Models), Jobs: []protocol.JobState{},
	}
	jobs, err := o.Store.ListJobsByDevice(c.ctx, c.device.ID)
	if err != nil {
		return w, err
	}
	refs, err := o.Store.UndeliveredChapters(c.ctx, c.device.ID)
	if err != nil {
		return w, err
	}
	undelivered := map[string][]int{}
	for _, r := range refs {
		undelivered[r.JobID] = append(undelivered[r.JobID], r.Chapter)
	}
	for _, j := range jobs {
		u := undelivered[j.ID]
		switch {
		case j.Status == store.JobCancelled:
			continue
		case j.Status == store.JobDone && len(u) == 0:
			continue
		}
		c.h.noteJob(j.ID, c.device.ID)
		if u == nil {
			u = []int{}
		}
		slices.Sort(u)
		app := ""
		if mi, ok := lookupModel(o.Models, j.Model); ok {
			app = mi.App
		}
		w.Jobs = append(w.Jobs, protocol.JobState{
			JobID: j.ID, BookID: j.BookID, Model: j.Model, App: app, Voice: j.Voice, Status: string(j.Status),
			Done: j.Done, Total: j.Total, UndeliveredChapters: u,
		})
	}
	return w, nil
}

// ---- writing ----

func (c *conn) write(typ websocket.MessageType, b []byte) error {
	ctx, cancel := context.WithTimeout(c.ctx, c.h.writeTimeout())
	defer cancel()
	return c.ws.Write(ctx, typ, b)
}

func (c *conn) send(m protocol.Message) error {
	b, err := protocol.Encode(m)
	if err != nil {
		return err
	}
	return c.write(websocket.MessageText, b)
}

// sendError reports a non-fatal error. A failed write ends the connection
// through the reader.
func (c *conn) sendError(code, msg, jobID string) {
	if err := c.send(protocol.Error{Code: code, Message: msg, JobID: jobID}); err != nil {
		c.shutdown(websocket.StatusInternalError, "write failed")
	}
}

// fatal sends an error and closes. Used before the connection is registered.
func (c *conn) fatal(code, msg string) {
	_ = c.send(protocol.Error{Code: code, Message: msg})
	_ = c.ws.Close(websocket.StatusPolicyViolation, code)
}

// shutdownWithError sends a fatal error to a running connection and closes it.
func (c *conn) shutdownWithError(code, msg string) {
	_ = c.send(protocol.Error{Code: code, Message: msg})
	c.shutdown(websocket.StatusPolicyViolation, code)
}

// shutdown closes a running connection; its reader then returns.
func (c *conn) shutdown(status websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		go func() {
			_ = c.ws.Close(status, reason)
			c.cancel()
		}()
	})
}

// ---- reading ----

func (c *conn) readLoop() {
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			c.sendError(protocol.CodeBadMessage, "clients send text messages only", "")
			continue
		}
		m, err := protocol.Decode(data)
		if err != nil {
			c.sendError(protocol.CodeBadMessage, "malformed or unknown message", "")
			continue
		}
		c.handle(m)
		if c.ctx.Err() != nil {
			return
		}
	}
}

func (c *conn) handle(m protocol.Message) {
	switch m := m.(type) {
	case protocol.JobOpen:
		c.onJobOpen(m)
	case protocol.JobChapter:
		c.onJobChapter(m)
	case protocol.JobClose:
		c.onJobClose(m)
	case protocol.ChapterAck:
		c.onChapterAck(m)
	case protocol.JobCancel:
		c.onJobCancel(m)
	case protocol.JobPriority:
		c.onJobPriority(m)
	default:
		c.sendError(protocol.CodeBadMessage, "unexpected "+m.MessageType(), "")
	}
}

// ---- loops ----

func (c *conn) wake() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *conn) pushLoop() {
	sweep := time.NewTicker(c.h.o.Server.SweepEvery)
	defer sweep.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.kick:
		case <-sweep.C:
			// Covers a revocation whose NOTIFY this server missed.
			if !c.deviceExists() {
				return
			}
		}
		if err := c.pushReady(); err != nil {
			if c.ctx.Err() == nil {
				c.log.Error("ws push", "err", err)
				c.shutdown(websocket.StatusInternalError, "push failed")
			}
			return
		}
	}
}

// deviceExists re-reads the device; a removed device is disconnected
// with error{revoked}. A database error keeps the connection.
func (c *conn) deviceExists() bool {
	_, err := c.h.o.Store.DeviceByID(c.ctx, c.device.ID)
	if errors.Is(err, store.ErrNotFound) {
		c.revoke()
		return false
	}
	if err != nil && c.ctx.Err() == nil {
		c.log.Warn("ws device check", "err", err)
	}
	return true
}

// revoke ends the connection of a removed device.
func (c *conn) revoke() {
	c.log.Info("ws device revoked")
	c.shutdownWithError(protocol.CodeRevoked, "this device was removed; pair again")
}

func (c *conn) tickLoop() {
	t := time.NewTicker(c.h.o.Server.ProgressEvery)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		case <-c.flush:
		}
		if err := c.flushPending(); err != nil {
			c.shutdown(websocket.StatusInternalError, "write failed")
			return
		}
	}
}

func (c *conn) pingLoop() {
	t := time.NewTicker(c.h.o.Server.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(c.ctx, c.h.writeTimeout())
		err := c.ws.Ping(ctx)
		cancel()
		if err != nil {
			c.shutdown(websocket.StatusGoingAway, "ping timeout")
			return
		}
	}
}

// setProgress records the latest progress of a job; now sends it at once
// (a chapter settled), otherwise the ticker throttles it.
func (c *conn) setProgress(p protocol.JobProgress, now bool) {
	c.mu.Lock()
	c.progress[p.JobID] = p
	c.mu.Unlock()
	if now {
		select {
		case c.flush <- struct{}{}:
		default:
		}
	}
}

func (c *conn) markJobDone(jobID string) {
	c.mu.Lock()
	c.jobsDone[jobID] = true
	c.mu.Unlock()
	select {
	case c.flush <- struct{}{}:
	default:
	}
}

func (c *conn) flushPending() error {
	c.mu.Lock()
	progress := make([]protocol.JobProgress, 0, len(c.progress))
	for _, p := range c.progress {
		progress = append(progress, p)
	}
	clear(c.progress)
	done := make([]string, 0, len(c.jobsDone))
	for id := range c.jobsDone {
		done = append(done, id)
	}
	clear(c.jobsDone)
	c.mu.Unlock()
	for _, p := range progress {
		if err := c.send(p); err != nil {
			return err
		}
	}
	for _, id := range done {
		if err := c.send(protocol.JobDone{JobID: id, Status: string(store.JobDone)}); err != nil {
			return err
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// lookupModel finds a registered model by id.
func lookupModel(m Models, id string) (engine.ModelInfo, bool) {
	for _, mi := range m.Models() {
		if mi.ID == id {
			return mi, true
		}
	}
	return engine.ModelInfo{}, false
}
