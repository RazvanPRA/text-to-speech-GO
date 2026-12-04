package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/netguard"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Synthesizer is the registry as the HTTP API uses it.
type Synthesizer interface {
	Models
	Synthesize(ctx context.Context, model string, req engine.Request) (engine.Audio, error)
}

// APIStore is what the HTTP API reads.
type APIStore interface {
	store.DeviceStore
	ListJobsByDevice(ctx context.Context, deviceID string) ([]store.Job, error)
	ListChapters(ctx context.Context, jobID string) ([]store.Chapter, error)
}

// APIOptions configures the authenticated /v1 routes.
type APIOptions struct {
	Store        APIStore
	Engines      Synthesizer
	Limits       config.Limits
	PeakDB       float64 // normalization, as for queued audio
	MaxGainDB    float64
	SynthTimeout time.Duration // one /v1/synthesize, waiting for an instance included
	Log          *slog.Logger
	Version      string // "abook-voice/<Version>" in the pair response
	// PairLimiter is the stricter per-IP bucket of POST /v1/pair; nil
	// disables it (the IP limiter of NewHandler still applies).
	PairLimiter *ratelimit.Limiter
	Now         func() time.Time // pairing expiry; nil means time.Now
}

const (
	maxSynthBody = 64 << 10
	maxPairBody  = 1 << 10
)

type apiError struct {
	Error string `json:"error"`
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, apiError{Error: msg})
}

// registerAPI adds the /v1 routes. Without options (no database to hold
// device tokens) they answer 503.
func registerAPI(mux *http.ServeMux, o *APIOptions) {
	routes := map[string]func(*APIOptions, store.Device, http.ResponseWriter, *http.Request){
		"GET /v1/models":      apiModels,
		"POST /v1/synthesize": apiSynthesize,
		"GET /v1/jobs":        apiJobs,
	}
	if o == nil {
		mux.HandleFunc("POST /v1/pair", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusServiceUnavailable, "no_database")
		})
	} else {
		mux.HandleFunc("POST /v1/pair", o.pair) // no token: this is how a device gets one
	}
	for pattern, h := range routes {
		if o == nil {
			mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
				fail(w, http.StatusServiceUnavailable, "no_database")
			})
			continue
		}
		mux.HandleFunc(pattern, o.authenticated(h))
	}
}

// bearerValid reports whether r carries a valid device token. netguard asks
// it only when the client's IP bucket is empty.
func bearerValid(st store.DeviceStore, r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || st == nil {
		return false
	}
	_, err := auth.Authenticate(r.Context(), st, strings.TrimSpace(tok))
	return err == nil
}

// authenticated checks "Authorization: Bearer <token>" like hello does.
func (o *APIOptions) authenticated(h func(*APIOptions, store.Device, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, protocol.CodeUnauthorized)
			return
		}
		d, err := auth.Authenticate(r.Context(), o.Store, strings.TrimSpace(tok))
		if errors.Is(err, auth.ErrUnauthorized) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, protocol.CodeUnauthorized)
			return
		}
		if err != nil {
			o.log().Error("http authenticate", "err", err)
			fail(w, http.StatusServiceUnavailable, protocol.CodeInternal)
			return
		}
		h(o, d, w, r)
	}
}

// pair exchanges a pairing code for a device token. The code never
// appears in a log; a refusal does not say why (wrong, expired, burned).
func (o *APIOptions) pair(w http.ResponseWriter, r *http.Request) {
	if o.PairLimiter != nil {
		addr, _ := netguard.ClientAddr(r)
		if ok, wait := o.PairLimiter.Allow(netguard.Key(addr)); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(max(int(math.Ceil(wait.Seconds())), 1)))
			fail(w, http.StatusTooManyRequests, protocol.CodeRateLimited)
			return
		}
	}
	var req protocol.PairRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairBody)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, protocol.CodeBadMessage)
		return
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	d, tok, err := auth.Pair(r.Context(), o.Store, req.Code, req.Name, now())
	switch {
	case errors.Is(err, auth.ErrBadName):
		fail(w, http.StatusBadRequest, protocol.CodeBadMessage)
		return
	case errors.Is(err, auth.ErrBadCode):
		o.log().Warn("pairing refused", "remote", r.RemoteAddr)
		fail(w, http.StatusUnauthorized, protocol.CodeInvalidCode)
		return
	case err != nil:
		o.log().Error("pairing", "err", err)
		fail(w, http.StatusServiceUnavailable, protocol.CodeInternal)
		return
	}
	o.log().Info("paired device", "device", d.ID, "remote", r.RemoteAddr)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, protocol.PairResponse{Token: tok, DeviceID: d.ID, Server: "abook-voice/" + o.Version, Protocol: protocol.Version})
}

func (o *APIOptions) log() *slog.Logger {
	if o.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Log
}

// protocolModels describes the registered models as welcome does.
func protocolModels(m Models) []protocol.Model {
	out := []protocol.Model{}
	for _, mi := range m.Models() {
		pm := protocol.Model{ID: mi.ID, Kind: string(mi.Kind), App: mi.App, Voices: []protocol.Voice{}}
		for _, v := range mi.Voices {
			pm.Voices = append(pm.Voices, protocol.Voice{Key: v.Key, Name: v.Name, Languages: v.Languages, SampleRate: v.SampleRate})
		}
		out = append(out, pm)
	}
	return out
}

func apiModels(o *APIOptions, _ store.Device, w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"models": protocolModels(o.Engines)})
}

type synthRequest struct {
	Model string `json:"model"`
	Voice string `json:"voice"`
	Text  string `json:"text"`
	Lang  string `json:"lang"`
}

// apiSynthesize returns one sentence as a PCM16 WAV. The text follows the
// same rules as job.chapter and never appears in a log or an error.
func apiSynthesize(o *APIOptions, d store.Device, w http.ResponseWriter, r *http.Request) {
	var req synthRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSynthBody)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		fail(w, http.StatusBadRequest, protocol.CodeBadMessage)
		return
	}
	if req.Text == "" || !store.ValidText(req.Text) || protocol.TextLen(req.Text) > o.Limits.MaxSentenceChars ||
		len(req.Lang) > maxLangBytes || !store.ValidText(req.Lang) {
		fail(w, http.StatusBadRequest, "invalid_text")
		return
	}
	m, voice, err := o.Engines.Resolve(req.Model, req.Voice)
	switch {
	case errors.Is(err, engine.ErrUnknownVoice):
		fail(w, http.StatusNotFound, protocol.CodeUnknownVoice)
		return
	case err != nil:
		fail(w, http.StatusNotFound, protocol.CodeUnknownModel)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), o.SynthTimeout)
	defer cancel()
	start := time.Now()
	a, err := o.Engines.Synthesize(ctx, m.ID, engine.Request{Voice: voice, Text: req.Text, Lang: req.Lang})
	if err != nil {
		switch {
		case errors.Is(err, engine.ErrEmptyText):
			fail(w, http.StatusBadRequest, "empty_text")
		case ctx.Err() != nil:
			fail(w, http.StatusServiceUnavailable, "timeout")
		default:
			o.log().Error("http synthesize", "device", d.ID, "model", m.ID, "len", len(req.Text), "err", err)
			fail(w, http.StatusInternalServerError, "engine")
		}
		return
	}
	samples := append([]float32(nil), a.Samples...)
	audio.Normalize(samples, o.PeakDB, o.MaxGainDB)
	var buf bytes.Buffer
	if err := audio.WriteWAV(&buf, samples, a.SampleRate); err != nil {
		fail(w, http.StatusInternalServerError, "audio")
		return
	}
	o.log().Info("http synthesize", "device", d.ID, "model", m.ID, "voice", voice, "len", len(req.Text),
		"ms", time.Since(start).Milliseconds())
	w.Header().Set("Content-Type", "audio/wav")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

type jobSummary struct {
	JobID    string         `json:"jobId"`
	BookID   string         `json:"bookId"`
	Model    string         `json:"model"`
	Voice    string         `json:"voice"`
	Status   string         `json:"status"`
	Done     int            `json:"done"`
	Total    int            `json:"total"`
	Chapters map[string]int `json:"chapters"`
}

func apiJobs(o *APIOptions, d store.Device, w http.ResponseWriter, r *http.Request) {
	jobs, err := o.Store.ListJobsByDevice(r.Context(), d.ID)
	if err != nil {
		o.log().Error("http jobs", "err", err)
		fail(w, http.StatusServiceUnavailable, protocol.CodeInternal)
		return
	}
	out := make([]jobSummary, 0, len(jobs))
	for _, j := range jobs {
		chs, err := o.Store.ListChapters(r.Context(), j.ID)
		if err != nil {
			o.log().Error("http jobs", "job", j.ID, "err", err)
			fail(w, http.StatusServiceUnavailable, protocol.CodeInternal)
			return
		}
		counts := map[string]int{}
		for _, c := range chs {
			counts[string(c.Status)]++
		}
		out = append(out, jobSummary{
			JobID: j.ID, BookID: j.BookID, Model: j.Model, Voice: j.Voice, Status: string(j.Status),
			Done: j.Done, Total: j.Total, Chapters: counts,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}
