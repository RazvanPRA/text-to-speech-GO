// Package engine defines the synthesis contract every TTS backend implements
// (sherpa, sidecar, command, openai-http, fake).
package engine

import (
	"context"
	"errors"
)

// Kind names the adapter family of an engine.
type Kind string

// Known engine kinds.
const (
	KindFake    Kind = "fake"
	KindSherpa  Kind = "sherpa"
	KindSidecar Kind = "sidecar"
	KindCommand Kind = "command"
)

// Info identifies an engine.
type Info struct {
	ID      string
	Kind    Kind
	Version string
}

// Voice is one speaker of a model.
type Voice struct {
	Key        string   `json:"key"`        // e.g. "af_heart"
	Name       string   `json:"name"`       // e.g. "Kokoro · Heart"
	Languages  []string `json:"languages"`  // BCP-47, e.g. "en-US"
	SampleRate int      `json:"sampleRate"` // Hz
}

// Request asks for one sentence. Synthesis always runs at speed 1.0.
type Request struct {
	Voice string
	Text  string
	Lang  string
	Extra map[string]string
}

// Audio is mono float32 PCM in [-1, 1].
type Audio struct {
	Samples    []float32
	SampleRate int
}

// DurationMs returns the audio length in milliseconds.
func (a Audio) DurationMs() int {
	if a.SampleRate <= 0 {
		return 0
	}
	return len(a.Samples) * 1000 / a.SampleRate
}

// Model is a loaded model instance. It is used by one goroutine at a time.
type Model interface {
	ID() string
	Voices() []Voice
	Synthesize(ctx context.Context, r Request) (Audio, error)
	Close() error
}

// Errors shared by all engines.
var (
	ErrUnknownVoice = errors.New("unknown voice")
	ErrEmptyText    = errors.New("empty text")
)
