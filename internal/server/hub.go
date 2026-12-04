package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/scheduler"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// HubStore is what the hub needs from the database.
type HubStore interface {
	store.DeviceStore
	store.JobStore
	BoostChapter(ctx context.Context, jobID string, chapter int, p store.Priority) error
}

// AudioReader reads stored sentence audio (audiostore.Store).
type AudioReader interface {
	Get(ctx context.Context, key [32]byte) (audio.Encoded, bool, error)
}

// Models lists and resolves the registered models (engine.Registry).
type Models interface {
	Models() []engine.ModelInfo
	Resolve(name, voice string) (engine.ModelInfo, string, error)
}

// HubOptions configures a Hub. Every field is required except Log.
type HubOptions struct {
	Store   HubStore
	Audio   AudioReader
	Models  Models
	Format  audio.Format // the one format the workers store
	Limits  config.Limits
	Server  config.Server
	Version string
	Log     *slog.Logger
}

// Hub serves /v1/ws: one connection per device, chapter push with flow
// control, acks, and scheduler events routed to the owning device. The
// database is the source of truth; events and the periodic sweep only
// decide when to look at it again.
type Hub struct {
	o HubOptions

	base   context.Context // parent of every connection; cancelled last in Close
	cancel context.CancelFunc

	mu        sync.Mutex
	conns     map[string]*conn  // device id → its connection
	jobDevice map[string]string // job id → device id, for routing events (connected devices only)
	pending   int               // sockets that have not finished hello
	closed    bool
	wg        sync.WaitGroup // live connections
}

var _ scheduler.Observer = (*Hub)(nil)

// NewHub returns a hub; call Close on shutdown.
func NewHub(o HubOptions) *Hub {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	base, cancel := context.WithCancel(context.Background())
	return &Hub{o: o, base: base, cancel: cancel, conns: map[string]*conn{}, jobDevice: map[string]string{}}
}

// ServeHTTP upgrades to a WebSocket and runs the connection until it ends.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	if h.pending >= h.maxPending() {
		h.mu.Unlock()
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	h.pending++
	h.wg.Add(1)
	h.mu.Unlock()
	defer h.wg.Done()
	pendingDone := false
	notPending := func() {
		if !pendingDone {
			pendingDone = true
			h.mu.Lock()
			h.pending--
			h.mu.Unlock()
		}
	}
	defer notPending()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept already wrote the HTTP error
	}
	// Until hello succeeds a peer is unknown: a hello is small.
	ws.SetReadLimit(maxHelloBytes)
	// The connection lives until it ends or the hub closes it.
	ctx, cancel := context.WithCancel(h.base)
	defer cancel()
	c := &conn{h: h, ws: ws, ctx: ctx, cancel: cancel, kick: make(chan struct{}, 1), flush: make(chan struct{}, 1),
		inFlight: map[chapterRef]bool{},
		progress: map[string]protocol.JobProgress{}, jobsDone: map[string]bool{}}
	c.log = h.o.Log.With("remote", r.RemoteAddr)
	c.helloDone = notPending
	c.run()
}

// register makes c the device's connection, replacing an older one.
func (h *Hub) register(c *conn) (old *conn, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errHubClosed
	}
	old = h.conns[c.device.ID]
	if old == nil && len(h.conns) >= h.o.Limits.MaxConnections {
		return nil, errBusy
	}
	h.conns[c.device.ID] = c
	return old, nil
}

func (h *Hub) unregister(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[c.device.ID] != c {
		return
	}
	delete(h.conns, c.device.ID)
	// Routes are only needed while the device is connected; welcome and the
	// handlers add them again. This keeps the map bounded.
	for job, d := range h.jobDevice {
		if d == c.device.ID {
			delete(h.jobDevice, job)
		}
	}
}

// Kick disconnects the device's connection with error{revoked}, if it has
// one. Call it once the device is removed.
func (h *Hub) Kick(deviceID string) {
	h.mu.Lock()
	c := h.conns[deviceID]
	h.mu.Unlock()
	if c != nil {
		go c.revoke()
	}
}

// RecheckDevices kicks every connected device that no longer exists. Serve
// calls it on each NOTIFY of db.DevicesChannel (`device remove` runs in
// another process); the per-connection sweep is the fallback.
func (h *Hub) RecheckDevices(ctx context.Context) {
	h.mu.Lock()
	ids := make([]string, 0, len(h.conns))
	for id := range h.conns {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		_, err := h.o.Store.DeviceByID(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			h.Kick(id)
		case err != nil:
			h.o.Log.Warn("ws device recheck", "device", id, "err", err)
			return
		}
	}
}

// forgetJob drops the route of a cancelled or rejected job.
func (h *Hub) forgetJob(jobID string) {
	h.mu.Lock()
	delete(h.jobDevice, jobID)
	h.mu.Unlock()
}

// maxPending caps sockets still in hello (unauthenticated).
func (h *Hub) maxPending() int { return 2*h.o.Limits.MaxConnections + 4 }

// noteJob remembers which device owns a job, for event routing.
func (h *Hub) noteJob(jobID, deviceID string) {
	h.mu.Lock()
	h.jobDevice[jobID] = deviceID
	h.mu.Unlock()
}

// connForJob returns the live connection of the job's device, if any.
func (h *Hub) connForJob(jobID string) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.jobDevice[jobID]
	if !ok {
		return nil
	}
	return h.conns[d]
}

// Close ends every connection with "going away" and waits for them.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.shutdown(websocket.StatusGoingAway, "server shutting down")
	}
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeGrace):
		h.cancel() // peers that do not answer the close, connections still in hello
		<-done
	}
	h.cancel()
}

// ---- scheduler.Observer: called from worker goroutines, must not block ----

// SentenceDone implements scheduler.Observer.
func (h *Hub) SentenceDone(ev scheduler.Event) { h.progressEvent(ev) }

// SentenceFailed implements scheduler.Observer.
func (h *Hub) SentenceFailed(ev scheduler.Event) { h.progressEvent(ev) }

func (h *Hub) progressEvent(ev scheduler.Event) {
	if !ev.Settled.Changed {
		return
	}
	if c := h.connForJob(ev.JobID); c != nil {
		c.setProgress(protocol.JobProgress{
			JobID: ev.JobID, Chapter: ev.Chapter,
			ChapterDone: ev.Settled.ChapterDone, ChapterTotal: ev.Settled.ChapterTotal,
			Done: ev.Settled.JobDone, Total: ev.Settled.JobTotal, RTF: ev.RTF,
		}, ev.Settled.ChapterSettled)
	}
}

// ChapterSettled implements scheduler.Observer.
func (h *Hub) ChapterSettled(jobID string, _ int, _ store.ChapterStatus) {
	if c := h.connForJob(jobID); c != nil {
		c.wake()
	}
}

// JobFinished implements scheduler.Observer.
func (h *Hub) JobFinished(jobID string) {
	if c := h.connForJob(jobID); c != nil {
		c.markJobDone(jobID)
	}
}

var (
	errHubClosed = errors.New("hub closed")
	errBusy      = errors.New("too many connections")
)

// maxHelloBytes is the read limit before authentication.
const maxHelloBytes = 4 << 10

// closeGrace is how long Close waits for close handshakes.
const closeGrace = 5 * time.Second

// writeTimeout bounds one write.
func (h *Hub) writeTimeout() time.Duration { return h.o.Server.WriteTimeout }
