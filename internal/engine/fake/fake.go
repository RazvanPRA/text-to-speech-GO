// Package fake is a deterministic test engine: a sine tone whose length is
// proportional to the text length. It needs no model files.
package fake

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
)

// Options tunes the fake model.
type Options struct {
	SampleRate int           // default 24000
	MsPerRune  int           // default 60
	MinMs      int           // default 200
	Delay      time.Duration // simulated synthesis time per request
}

// Model implements engine.Model.
type Model struct {
	opt    Options
	voices []engine.Voice
}

// New returns a fake model with voices "fake-a" (440 Hz) and "fake-b" (220 Hz).
func New(opt Options) *Model {
	if opt.SampleRate <= 0 {
		opt.SampleRate = 24000
	}
	if opt.MsPerRune <= 0 {
		opt.MsPerRune = 60
	}
	if opt.MinMs <= 0 {
		opt.MinMs = 200
	}
	langs := []string{"en-US"}
	return &Model{opt: opt, voices: []engine.Voice{
		{Key: "fake-a", Name: "Fake · A", Languages: langs, SampleRate: opt.SampleRate},
		{Key: "fake-b", Name: "Fake · B", Languages: langs, SampleRate: opt.SampleRate},
	}}
}

// ID implements engine.Model.
func (m *Model) ID() string { return "fake" }

// Voices implements engine.Model.
func (m *Model) Voices() []engine.Voice { return m.voices }

// Close implements engine.Model.
func (m *Model) Close() error { return nil }

// Synthesize implements engine.Model.
func (m *Model) Synthesize(ctx context.Context, r engine.Request) (engine.Audio, error) {
	freq, ok := map[string]float64{"fake-a": 440, "fake-b": 220}[r.Voice]
	if !ok {
		return engine.Audio{}, engine.ErrUnknownVoice
	}
	text := strings.TrimSpace(r.Text)
	if text == "" {
		return engine.Audio{}, engine.ErrEmptyText
	}
	if m.opt.Delay > 0 {
		t := time.NewTimer(m.opt.Delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return engine.Audio{}, ctx.Err()
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return engine.Audio{}, err
	}
	ms := max(len([]rune(text))*m.opt.MsPerRune, m.opt.MinMs)
	n := ms * m.opt.SampleRate / 1000
	s := make([]float32, n)
	step := 2 * math.Pi * freq / float64(m.opt.SampleRate)
	for i := range s {
		s[i] = float32(0.3 * math.Sin(step*float64(i)))
	}
	return engine.Audio{Samples: s, SampleRate: m.opt.SampleRate}, nil
}
