// Package sherpa runs sherpa-onnx (v1.13.8, the same as the ABook app) models
// described by a manifest: Kokoro and VITS/Piper. It needs cgo and the
// sherpa-onnx shared libraries (see Dockerfile).
package sherpa

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	so "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
)

// Options override the manifest's runtime defaults (zero keeps the default).
type Options struct {
	NumThreads int
	Provider   string
}

// Errors returned by the adapter. They never contain the text.
var (
	ErrGenerate    = errors.New("sherpa: generation failed")
	ErrUnsupported = errors.New("sherpa: unsupported model kind")
	ErrInvalidText = errors.New("text contains a NUL byte")
)

// Model is one loaded sherpa-onnx instance. Not safe for concurrent use; the
// engine.Registry hands it to one goroutine at a time.
type Model struct {
	id     string
	tts    *so.OfflineTts
	voices []engine.Voice
	sids   map[string]int
	rate   int
}

var _ engine.Model = (*Model)(nil)

// Spec registers manifest m (installed under dir) with an engine.Registry.
// instances <= 0 uses the manifest default.
func Spec(m models.Manifest, dir string, instances int, opt Options) engine.Spec {
	if instances <= 0 {
		instances = m.Defaults.Instances
	}
	return engine.Spec{
		ID: m.ID, Kind: engine.KindSherpa, App: m.AppModel, Rev: m.Archive.SHA256, Voices: Voices(m), Instances: instances,
		New: func() (engine.Model, error) { return New(m, dir, opt) },
	}
}

// Voices lists a manifest's voices in engine form.
func Voices(m models.Manifest) []engine.Voice {
	out := make([]engine.Voice, 0, len(m.Voices))
	for _, v := range m.Voices {
		out = append(out, engine.Voice{Key: v.Key, Name: v.Name, Languages: m.Languages, SampleRate: m.SampleRate})
	}
	return out
}

// New loads an instance of m from dir (the model's installed folder).
func New(m models.Manifest, dir string, opt Options) (*Model, error) {
	cfg, err := Config(m, dir, opt)
	if err != nil {
		return nil, err
	}
	tts := so.NewOfflineTts(cfg)
	if tts == nil {
		return nil, fmt.Errorf("sherpa: cannot load %s from %s", m.ID, dir)
	}
	md := &Model{id: m.ID, tts: tts, voices: Voices(m), sids: map[string]int{}, rate: tts.SampleRate()}
	if md.rate != m.SampleRate {
		_ = md.Close()
		return nil, fmt.Errorf("sherpa: %s runs at %d Hz, manifest says %d", m.ID, md.rate, m.SampleRate)
	}
	n := tts.NumSpeakers()
	for _, v := range m.Voices {
		if v.SID >= max(n, 1) {
			_ = md.Close()
			return nil, fmt.Errorf("sherpa: %s voice %s: sid %d but the model has %d speakers", m.ID, v.Key, v.SID, n)
		}
		md.sids[v.Key] = v.SID
	}
	return md, nil
}

// Config builds the sherpa-onnx configuration exactly like ABook's
// NeuralModels.kt: MaxNumSentences 1, explicit scales, speed 1.0.
func Config(m models.Manifest, dir string, opt Options) (*so.OfflineTtsConfig, error) {
	if err := m.Validate(); err != nil { // paths must stay inside keep, sids >= 0
		return nil, err
	}
	file := func(key string) string {
		if v := m.Config[key]; v != "" {
			return filepath.Join(dir, filepath.FromSlash(v))
		}
		return ""
	}
	var errs []error
	scale := func(key string, def float32) float32 {
		v, ok := m.Config[key]
		if !ok {
			return def
		}
		f, err := strconv.ParseFloat(v, 32)
		if err != nil || !(f > 0) || math.IsInf(f, 0) { // also rejects NaN
			errs = append(errs, fmt.Errorf("config %s=%q: want a positive number", key, v))
		}
		return float32(f)
	}
	var mc so.OfflineTtsModelConfig
	switch m.Kind {
	case "kokoro":
		mc.Kokoro = so.OfflineTtsKokoroModelConfig{
			Model: file("model"), Voices: file("voices"), Tokens: file("tokens"),
			Lexicon: file("lexicon"), DataDir: file("dataDir"), Lang: m.Config["lang"],
			LengthScale: scale("lengthScale", 1.0),
		}
	case "vits":
		mc.Vits = so.OfflineTtsVitsModelConfig{
			Model: file("model"), Tokens: file("tokens"), Lexicon: file("lexicon"), DataDir: file("dataDir"),
			NoiseScale: scale("noiseScale", 0.667), NoiseScaleW: scale("noiseScaleW", 0.8),
			LengthScale: scale("lengthScale", 1.0),
		}
	default:
		return nil, fmt.Errorf("%w %q (%s)", ErrUnsupported, m.Kind, m.ID)
	}
	if m.Config["model"] == "" || m.Config["tokens"] == "" {
		errs = append(errs, errors.New("config needs model and tokens"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("sherpa %s: %w", m.ID, err)
	}
	mc.NumThreads = firstPositive(opt.NumThreads, m.Defaults.NumThreads, 2)
	mc.Provider = firstNonEmpty(opt.Provider, m.Defaults.Provider, "cpu")
	mc.Debug = 0 // debug output prints the input text to stderr
	return &so.OfflineTtsConfig{Model: mc, MaxNumSentences: 1}, nil
}

// ID implements engine.Model.
func (m *Model) ID() string { return m.id }

// Voices implements engine.Model.
func (m *Model) Voices() []engine.Voice { return m.voices }

// SampleRate is the model's output rate in Hz.
func (m *Model) SampleRate() int { return m.rate }

// Synthesize implements engine.Model. The cgo call cannot be interrupted, so
// ctx is only checked before it starts.
func (m *Model) Synthesize(ctx context.Context, r engine.Request) (engine.Audio, error) {
	sid, ok := m.sids[r.Voice]
	if !ok {
		return engine.Audio{}, fmt.Errorf("%s: %w %q", m.id, engine.ErrUnknownVoice, r.Voice)
	}
	text := strings.TrimSpace(r.Text)
	if text == "" {
		return engine.Audio{}, engine.ErrEmptyText
	}
	if strings.IndexByte(text, 0) >= 0 { // C strings would silently truncate
		return engine.Audio{}, ErrInvalidText
	}
	if err := ctx.Err(); err != nil {
		return engine.Audio{}, err
	}
	if m.tts == nil {
		return engine.Audio{}, errors.New("sherpa: model closed")
	}
	out := m.tts.Generate(text, sid, 1.0)
	if out == nil || len(out.Samples) == 0 {
		return engine.Audio{}, fmt.Errorf("%s: %w", m.id, ErrGenerate)
	}
	return engine.Audio{Samples: out.Samples, SampleRate: out.SampleRate}, nil
}

// Close implements engine.Model.
func (m *Model) Close() error {
	if m.tts != nil {
		so.DeleteOfflineTts(m.tts)
		m.tts = nil
	}
	return nil
}

func firstPositive(v ...int) int {
	for _, x := range v {
		if x > 0 {
			return x
		}
	}
	return 0
}

func firstNonEmpty(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}
