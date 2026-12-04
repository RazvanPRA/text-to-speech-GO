package engine_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
)

// counted wraps the fake model to count concurrent use and closes.
type counted struct {
	*fake.Model
	inUse, peak, closed *atomic.Int32
}

func (c counted) Synthesize(ctx context.Context, r engine.Request) (engine.Audio, error) {
	n := c.inUse.Add(1)
	defer c.inUse.Add(-1)
	for {
		p := c.peak.Load()
		if n <= p || c.peak.CompareAndSwap(p, n) {
			break
		}
	}
	return c.Model.Synthesize(ctx, r)
}

func (c counted) Close() error { c.closed.Add(1); return nil }

type counters struct{ loads, inUse, peak, closed atomic.Int32 }

func spec(id string, instances int, c *counters, delay time.Duration) engine.Spec {
	voices := fake.New(fake.Options{}).Voices()
	return engine.Spec{ID: id, Kind: engine.KindFake, Voices: voices, Instances: instances, New: func() (engine.Model, error) {
		c.loads.Add(1)
		return counted{Model: fake.New(fake.Options{Delay: delay}), inUse: &c.inUse, peak: &c.peak, closed: &c.closed}, nil
	}}
}

func TestPoolLimitsConcurrencyAndReusesInstances(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	if err := r.Register(spec("m", 2, &c, 5*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := r.Synthesize(context.Background(), "m", engine.Request{Voice: "fake-a", Text: "hi"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if c.peak.Load() > 2 {
		t.Fatalf("peak concurrency %d > 2 instances", c.peak.Load())
	}
	if c.loads.Load() > 2 {
		t.Fatalf("loaded %d instances, want <= 2", c.loads.Load())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if c.closed.Load() != c.loads.Load() {
		t.Fatalf("closed %d of %d instances", c.closed.Load(), c.loads.Load())
	}
}

func TestAcquireWaitsAndHonoursContext(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	_ = r.Register(spec("m", 1, &c, 0))
	l, err := r.Acquire(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.Acquire(ctx, "m"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	l.Release()
	l.Release() // idempotent
	l2, err := r.Acquire(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	l2.Release()
	if c.loads.Load() != 1 {
		t.Fatalf("loads %d", c.loads.Load())
	}
}

func TestReleaseAfterCloseClosesInstance(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	_ = r.Register(spec("m", 1, &c, 0))
	l, err := r.Acquire(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	l.Release()
	if c.closed.Load() != 1 {
		t.Fatalf("closed %d", c.closed.Load())
	}
	if _, err := r.Acquire(context.Background(), "m"); !errors.Is(err, engine.ErrRegistryClosed) {
		t.Fatalf("got %v", err)
	}
}

func TestLoadErrorsAreReportedAndRetried(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	r := engine.NewRegistry()
	_ = r.Register(engine.Spec{ID: "m", Voices: fake.New(fake.Options{}).Voices(), New: func() (engine.Model, error) {
		if fail.Load() {
			return nil, errors.New("bad model file")
		}
		return fake.New(fake.Options{}), nil
	}})
	if err := r.Warm(context.Background()); err == nil {
		t.Fatal("warm hid a load error")
	}
	if err := r.Check(context.Background()); err == nil {
		t.Fatal("health ok after a failed load")
	}
	fail.Store(false)
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterAndLookupErrors(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	if err := r.Check(context.Background()); err == nil {
		t.Fatal("empty registry reported healthy")
	}
	if err := r.Register(spec("m", 0, &c, 0)); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(spec("m", 1, &c, 0)); err == nil {
		t.Fatal("duplicate accepted")
	}
	if err := r.Register(engine.Spec{ID: "x", New: spec("x", 1, &c, 0).New}); err == nil {
		t.Fatal("model without voices accepted")
	}
	if _, err := r.Acquire(context.Background(), "zzz"); !errors.Is(err, engine.ErrUnknownModel) {
		t.Fatalf("got %v", err)
	}
	if got := r.Models(); len(got) != 1 || got[0].Instances != 1 {
		t.Fatalf("models %+v", got)
	}
}

func TestReleasedLeaseIsDead(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	_ = r.Register(spec("m", 1, &c, 0))
	l, err := r.Acquire(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	if _, err := l.Synthesize(context.Background(), engine.Request{Voice: "fake-a", Text: "x"}); !errors.Is(err, engine.ErrLeaseReleased) {
		t.Fatalf("got %v", err)
	}
	if l.Model() != nil {
		t.Fatal("released lease still exposes its model")
	}
}

func TestCloseWakesWaitersWithoutLoading(t *testing.T) {
	var c counters
	r := engine.NewRegistry()
	_ = r.Register(spec("m", 1, &c, 0))
	l, err := r.Acquire(context.Background(), "m")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := r.Acquire(context.Background(), "m")
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the waiter block on the slot
	_ = r.Close()
	if err := <-errc; !errors.Is(err, engine.ErrRegistryClosed) {
		t.Fatalf("waiter got %v", err)
	}
	l.Release()
	if c.loads.Load() != 1 {
		t.Fatalf("loaded %d instances during shutdown", c.loads.Load())
	}
}

func TestLookupAndResolve(t *testing.T) {
	r := engine.NewRegistry()
	var c counters
	k := spec("kokoro-v1_0-int8", 1, &c, 0)
	k.App = "kokoro"
	if err := r.Register(k); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(spec("other", 1, &c, 0)); err != nil {
		t.Fatal(err)
	}
	first := k.Voices[0].Key

	if m, ok := r.Lookup("kokoro-v1_0-int8"); !ok || m.App != "kokoro" {
		t.Fatalf("lookup: %+v %v", m, ok)
	}
	if _, ok := r.Lookup("kokoro"); ok {
		t.Fatal("lookup matched an app name")
	}
	for _, name := range []string{"kokoro", "kokoro-v1_0-int8"} {
		m, v, err := r.Resolve(name, "")
		if err != nil || m.ID != "kokoro-v1_0-int8" || v != first {
			t.Fatalf("resolve %q: %+v %q %v", name, m, v, err)
		}
	}
	if _, v, err := r.Resolve("kokoro", first); err != nil || v != first {
		t.Fatalf("resolve with voice: %q %v", v, err)
	}
	if _, _, err := r.Resolve("kokoro", "nobody"); !errors.Is(err, engine.ErrUnknownVoice) {
		t.Fatalf("unknown voice: %v", err)
	}
	if _, _, err := r.Resolve("xtts", ""); !errors.Is(err, engine.ErrUnknownModel) {
		t.Fatalf("unknown model: %v", err)
	}
	// Two registered models with the same app name: only ids resolve.
	k2 := spec("kokoro-fp32", 1, &c, 0)
	k2.App = "kokoro"
	if err := r.Register(k2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Resolve("kokoro", ""); !errors.Is(err, engine.ErrUnknownModel) {
		t.Fatalf("ambiguous app name: %v", err)
	}
	if m, _, err := r.Resolve("kokoro-fp32", ""); err != nil || m.ID != "kokoro-fp32" {
		t.Fatalf("id still resolves: %+v %v", m, err)
	}
}
