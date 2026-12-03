package fake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
)

var _ engine.Model = (*Model)(nil)

func TestLengthProportionalToText(t *testing.T) {
	m := New(Options{})
	a, err := m.Synthesize(context.Background(), engine.Request{Voice: "fake-a", Text: "Hello world"})
	if err != nil {
		t.Fatal(err)
	}
	if a.SampleRate != 24000 || a.DurationMs() != 11*60 {
		t.Fatalf("rate %d dur %d", a.SampleRate, a.DurationMs())
	}
	for _, v := range a.Samples {
		if v < -1 || v > 1 {
			t.Fatalf("sample out of range: %v", v)
		}
	}
}

func TestMinimumDuration(t *testing.T) {
	a, err := New(Options{}).Synthesize(context.Background(), engine.Request{Voice: "fake-b", Text: "a"})
	if err != nil || a.DurationMs() != 200 {
		t.Fatalf("dur %d err %v", a.DurationMs(), err)
	}
}

func TestErrors(t *testing.T) {
	m := New(Options{})
	if _, err := m.Synthesize(context.Background(), engine.Request{Voice: "nope", Text: "x"}); !errors.Is(err, engine.ErrUnknownVoice) {
		t.Fatalf("got %v", err)
	}
	if _, err := m.Synthesize(context.Background(), engine.Request{Voice: "fake-a", Text: "  "}); !errors.Is(err, engine.ErrEmptyText) {
		t.Fatalf("got %v", err)
	}
}

func TestCancelDuringDelay(t *testing.T) {
	m := New(Options{Delay: time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := m.Synthesize(ctx, engine.Request{Voice: "fake-a", Text: "x"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
