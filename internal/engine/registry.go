package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
)

// Factory loads one instance of a model. Loading can be slow (Kokoro reads
// ~100 MB), so instances are created lazily, on first use.
type Factory func() (Model, error)

// Spec registers a model with the Registry.
type Spec struct {
	ID        string
	Kind      Kind
	App       string  // the ABook app's short name for the model ("kokoro"), if any
	Voices    []Voice // known without loading the model
	Rev       string  // changes whenever the model's output may change (the archive sha256); part of the audio cache key
	Instances int     // how many may run at once (>= 1)
	New       Factory
}

// ModelInfo describes a registered model without loading it.
type ModelInfo struct {
	ID        string  `json:"id"`
	Kind      Kind    `json:"kind"`
	App       string  `json:"app,omitempty"`
	Rev       string  `json:"rev,omitempty"`
	Voices    []Voice `json:"voices"`
	Instances int     `json:"instances"`
}

// Errors returned by the Registry.
var (
	ErrUnknownModel   = errors.New("unknown model")
	ErrRegistryClosed = errors.New("engine registry closed")
	ErrLeaseReleased  = errors.New("lease already released")
)

// Registry owns every model's instance pool. A Model is used by one goroutine
// at a time; parallelism comes from several instances of the same model.
// The scheduler only calls Acquire and Lease.Release.
type Registry struct {
	mu     sync.Mutex
	pools  map[string]*pool
	closed bool
	done   chan struct{} // closed by Close: wakes waiting Acquire calls
}

type pool struct {
	spec  Spec
	slots chan struct{} // one token per instance that may be in use
	mu    sync.Mutex
	idle  []Model
	err   error // last load error, nil after a successful load
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{pools: map[string]*pool{}, done: make(chan struct{})} }

// Register adds a model. Instances < 1 means 1.
func (r *Registry) Register(s Spec) error {
	if s.ID == "" || s.New == nil {
		return errors.New("register: id and factory are required")
	}
	if len(s.Voices) == 0 {
		return fmt.Errorf("register %s: no voices", s.ID)
	}
	s.Instances = max(s.Instances, 1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRegistryClosed
	}
	if _, dup := r.pools[s.ID]; dup {
		return fmt.Errorf("register %s: already registered", s.ID)
	}
	p := &pool{spec: s, slots: make(chan struct{}, s.Instances)}
	for range s.Instances {
		p.slots <- struct{}{}
	}
	r.pools[s.ID] = p
	return nil
}

// Models lists the registered models, sorted by id.
func (r *Registry) Models() []ModelInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]ModelInfo, 0, len(r.pools))
	for _, p := range r.pools {
		out = append(out, ModelInfo{ID: p.spec.ID, Kind: p.spec.Kind, App: p.spec.App, Rev: p.spec.Rev, Voices: p.spec.Voices, Instances: p.spec.Instances})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Lookup returns a registered model by id.
func (r *Registry) Lookup(id string) (ModelInfo, bool) {
	for _, m := range r.Models() {
		if m.ID == id {
			return m, true
		}
	}
	return ModelInfo{}, false
}

// Resolve finds a registered model by id, or by the app's short name when
// exactly one registered model has it, and checks the voice (empty: the
// model's first voice). Only registered (installed and loaded) models
// resolve, so a job for anything else is refused up front.
func (r *Registry) Resolve(name, voice string) (ModelInfo, string, error) {
	var hits []ModelInfo
	for _, m := range r.Models() {
		if m.ID == name {
			hits = []ModelInfo{m}
			break
		}
		if m.App != "" && m.App == name {
			hits = append(hits, m)
		}
	}
	if len(hits) != 1 {
		return ModelInfo{}, "", ErrUnknownModel
	}
	m := hits[0]
	if voice == "" {
		return m, m.Voices[0].Key, nil
	}
	for _, v := range m.Voices {
		if v.Key == voice {
			return m, voice, nil
		}
	}
	return ModelInfo{}, "", ErrUnknownVoice
}

// Lease is an instance checked out of the pool. Release it exactly once.
type Lease struct {
	m        Model
	r        *Registry
	p        *pool
	once     sync.Once
	released atomic.Bool // a released lease must not touch the instance again
}

// Synthesize runs on the leased instance.
func (l *Lease) Synthesize(ctx context.Context, r Request) (Audio, error) {
	if l.released.Load() {
		return Audio{}, ErrLeaseReleased
	}
	return l.m.Synthesize(ctx, r)
}

// Model is the leased instance; do not keep it after Release, and do not Close it.
func (l *Lease) Model() Model {
	if l.released.Load() {
		return nil
	}
	return l.m
}

// Release returns the instance to its pool (or closes it if the registry was
// closed meanwhile).
func (l *Lease) Release() {
	l.once.Do(func() {
		l.released.Store(true)
		// r.mu is held while parking the instance so Close cannot miss it.
		l.r.mu.Lock()
		closed := l.r.closed
		if !closed {
			l.p.mu.Lock()
			l.p.idle = append(l.p.idle, l.m)
			l.p.mu.Unlock()
		}
		l.r.mu.Unlock()
		if closed {
			_ = l.m.Close()
		}
		l.p.slots <- struct{}{}
	})
}

// Acquire waits for a free instance of model id, loading one if none is idle.
func (r *Registry) Acquire(ctx context.Context, id string) (*Lease, error) {
	r.mu.Lock()
	p, ok := r.pools[id]
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return nil, ErrRegistryClosed
	}
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownModel, id)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.done:
		return nil, ErrRegistryClosed
	case <-p.slots:
	}
	r.mu.Lock()
	closed = r.closed
	r.mu.Unlock()
	if closed { // do not load a model during shutdown
		p.slots <- struct{}{}
		return nil, ErrRegistryClosed
	}
	p.mu.Lock()
	if n := len(p.idle); n > 0 {
		m := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return &Lease{m: m, r: r, p: p}, nil
	}
	p.mu.Unlock()
	m, err := p.spec.New()
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
	if err != nil {
		p.slots <- struct{}{}
		return nil, fmt.Errorf("load %s: %w", id, err)
	}
	return &Lease{m: m, r: r, p: p}, nil
}

// Synthesize acquires an instance of model, synthesizes r and releases it.
func (r *Registry) Synthesize(ctx context.Context, model string, req Request) (Audio, error) {
	l, err := r.Acquire(ctx, model)
	if err != nil {
		return Audio{}, err
	}
	defer l.Release()
	return l.Synthesize(ctx, req)
}

// Warm loads one instance of every model, so a broken model fails at start-up.
func (r *Registry) Warm(ctx context.Context) error {
	var errs []error
	for _, m := range r.Models() {
		l, err := r.Acquire(ctx, m.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		l.Release()
	}
	return errors.Join(errs...)
}

// Name implements server.Health.
func (r *Registry) Name() string { return "engine" }

// Check implements server.Health without synthesizing: it fails when no model
// is registered or the last load of a model failed. (A probe synthesis every
// 15 s would cost real CPU with Kokoro.)
func (r *Registry) Check(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRegistryClosed
	}
	if len(r.pools) == 0 {
		return errors.New("no models registered")
	}
	var errs []error
	for id, p := range r.pools {
		p.mu.Lock()
		if p.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, p.err))
		}
		p.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Close closes idle instances now; leased ones are closed on Release.
func (r *Registry) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	close(r.done)
	var idle []Model
	for _, p := range r.pools {
		p.mu.Lock()
		idle = append(idle, p.idle...)
		p.idle = nil
		p.mu.Unlock()
	}
	r.mu.Unlock()
	var errs []error
	for _, m := range idle {
		errs = append(errs, m.Close())
	}
	return errors.Join(errs...)
}
