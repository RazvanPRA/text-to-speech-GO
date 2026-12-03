// Package memstore is an in-memory store.Store for unit tests. It follows
// the same contract as pgstore (both pass storetest.Run).
package memstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

type chapterKey struct {
	job string
	idx int
}

type sentence struct {
	sha1    [20]byte
	text    string
	hasText bool
	status  string
}

// Store is the in-memory store. The zero value is not usable; call New.
type Store struct {
	mu        sync.Mutex
	now       func() time.Time
	devices   map[string]store.Device
	jobs      map[string]store.Job
	chapters  map[chapterKey]store.Chapter
	sentences map[chapterKey]map[int]*sentence
	cache     map[[32]byte]store.CacheEntry
}

var _ store.Store = (*Store)(nil)

// New returns an empty store. now may be nil (time.Now).
func New(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{
		now:       now,
		devices:   map[string]store.Device{},
		jobs:      map[string]store.Job{},
		chapters:  map[chapterKey]store.Chapter{},
		sentences: map[chapterKey]map[int]*sentence{},
		cache:     map[[32]byte]store.CacheEntry{},
	}
}

// Close implements store.Store.
func (s *Store) Close() {}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- devices ----

// CreateDevice implements store.DeviceStore.
func (s *Store) CreateDevice(_ context.Context, name string, tokenHash []byte) (store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if bytes.Equal(d.TokenHash, tokenHash) {
			return store.Device{}, store.ErrConflict
		}
	}
	d := store.Device{ID: newID(), Name: name, TokenHash: bytes.Clone(tokenHash), CreatedAt: s.now()}
	s.devices[d.ID] = d
	return d, nil
}

// DeviceByTokenHash implements store.DeviceStore.
func (s *Store) DeviceByTokenHash(_ context.Context, tokenHash []byte) (store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.devices {
		if bytes.Equal(d.TokenHash, tokenHash) {
			return d, nil
		}
	}
	return store.Device{}, store.ErrNotFound
}

// TouchDevice implements store.DeviceStore.
func (s *Store) TouchDevice(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return store.ErrNotFound
	}
	t := s.now()
	d.LastSeenAt = &t
	s.devices[id] = d
	return nil
}

// ListDevices implements store.DeviceStore.
func (s *Store) ListDevices(context.Context) ([]store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.Device, 0, len(s.devices))
	for _, d := range s.devices {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// DeleteDevice implements store.DeviceStore (cascades to the device's jobs).
func (s *Store) DeleteDevice(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.devices[id]; !ok {
		return store.ErrNotFound
	}
	delete(s.devices, id)
	for jid, j := range s.jobs {
		if j.DeviceID == id {
			s.deleteJobLocked(jid)
		}
	}
	return nil
}

// ---- jobs ----

// CreateJob implements store.JobStore.
func (s *Store) CreateJob(_ context.Context, nj store.NewJob) (store.Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[nj.ID]; ok {
		return j, false, nil
	}
	if nj.DeviceID != "" {
		if _, ok := s.devices[nj.DeviceID]; !ok {
			return store.Job{}, false, store.ErrNotFound
		}
	}
	t := s.now()
	j := store.Job{
		ID: nj.ID, DeviceID: nj.DeviceID, BookID: nj.BookID, Model: nj.Model, Voice: nj.Voice,
		Lang: nj.Lang, Priority: nj.Priority, Status: store.JobOpen, ChapterCount: nj.ChapterCount,
		CreatedAt: t, UpdatedAt: t,
	}
	s.jobs[j.ID] = j
	return j, true, nil
}

// GetJob implements store.JobStore.
func (s *Store) GetJob(_ context.Context, id string) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}
	return j, nil
}

// AddChapter implements store.JobStore.
func (s *Store) AddChapter(_ context.Context, jobID string, chapter int, in []store.SentenceInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return store.ErrNotFound
	}
	if j.Status != store.JobOpen {
		return store.ErrJobNotOpen
	}
	k := chapterKey{jobID, chapter}
	if _, ok := s.chapters[k]; !ok {
		s.chapters[k] = store.Chapter{JobID: jobID, Idx: chapter, Status: store.ChapterPending}
		s.sentences[k] = map[int]*sentence{}
	}
	m := s.sentences[k]
	for _, se := range in {
		if _, ok := m[se.Idx]; ok {
			continue
		}
		m[se.Idx] = &sentence{sha1: store.TextSHA1(se.Text), text: se.Text, hasText: true, status: "pending"}
	}
	c := s.chapters[k]
	c.SentenceCount = len(m)
	s.chapters[k] = c
	return nil
}

// CloseJob implements store.JobStore.
func (s *Store) CloseJob(_ context.Context, jobID string) (store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}
	if j.Status != store.JobOpen {
		return j, store.ErrJobNotOpen
	}
	total := 0
	for k, m := range s.sentences {
		if k.job == jobID {
			total += len(m)
		}
	}
	j.Status, j.Total, j.UpdatedAt = store.JobQueued, total, s.now()
	s.jobs[jobID] = j
	return j, nil
}

// CancelJob implements store.JobStore.
func (s *Store) CancelJob(_ context.Context, jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return store.ErrNotFound
	}
	if j.Status == store.JobOpen || j.Status == store.JobQueued {
		j.Status, j.UpdatedAt = store.JobCancelled, s.now()
		s.jobs[jobID] = j
	}
	for k, m := range s.sentences {
		if k.job != jobID {
			continue
		}
		for _, se := range m {
			if se.status == "pending" || se.status == "synth" {
				se.status = "cancelled"
			}
			se.text, se.hasText = "", false
		}
	}
	return nil
}

// ListJobsByDevice implements store.JobStore.
func (s *Store) ListJobsByDevice(_ context.Context, deviceID string) ([]store.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.Job{}
	for _, j := range s.jobs {
		if j.DeviceID == deviceID {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.Before(out[b].CreatedAt) })
	return out, nil
}

// ListChapters implements store.JobStore.
func (s *Store) ListChapters(_ context.Context, jobID string) ([]store.Chapter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.Chapter{}
	for k, c := range s.chapters {
		if k.job == jobID {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Idx < out[b].Idx })
	return out, nil
}

// ChapterSentences implements store.JobStore.
func (s *Store) ChapterSentences(_ context.Context, jobID string, chapter int) ([]store.Sentence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.Sentence{}
	for idx, se := range s.sentences[chapterKey{jobID, chapter}] {
		out = append(out, store.Sentence{Idx: idx, TextSHA1: se.sha1, Text: se.text, HasText: se.hasText, Status: se.status})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Idx < out[b].Idx })
	return out, nil
}

// MarkChapterReady implements store.JobStore.
func (s *Store) MarkChapterReady(_ context.Context, jobID string, chapter int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chapterKey{jobID, chapter}
	c, ok := s.chapters[k]
	if !ok || (c.Status != store.ChapterPending && c.Status != store.ChapterSynth) {
		return false, nil
	}
	t := s.now()
	c.Status, c.ReadyAt = store.ChapterReady, &t
	s.chapters[k] = c
	return true, nil
}

// MarkChapterDelivered implements store.JobStore.
func (s *Store) MarkChapterDelivered(_ context.Context, jobID string, chapter int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chapterKey{jobID, chapter}
	c, ok := s.chapters[k]
	if !ok || c.Status != store.ChapterReady {
		return false, nil
	}
	t := s.now()
	c.Status, c.DeliveredAt = store.ChapterDelivered, &t
	s.chapters[k] = c
	for _, se := range s.sentences[k] {
		se.text, se.hasText = "", false
	}
	return true, nil
}

func (s *Store) deleteJobLocked(id string) {
	delete(s.jobs, id)
	for k := range s.chapters {
		if k.job == id {
			delete(s.chapters, k)
			delete(s.sentences, k)
		}
	}
}

// ---- audio cache ----

// GetCache implements store.CacheStore.
func (s *Store) GetCache(_ context.Context, key [32]byte) (store.CacheEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok {
		return store.CacheEntry{}, store.ErrNotFound
	}
	e.LastUsedAt = s.now()
	s.cache[key] = e
	return e, nil
}

// PutCache implements store.CacheStore.
func (s *Store) PutCache(_ context.Context, e store.CacheEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.LastUsedAt = s.now()
	s.cache[e.Key] = e
	return nil
}

// CacheTotalBytes implements store.CacheStore.
func (s *Store) CacheTotalBytes(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, e := range s.cache {
		n += e.Bytes
	}
	return n, nil
}

// EvictCache implements store.CacheStore.
func (s *Store) EvictCache(_ context.Context, maxBytes int64) ([]store.CacheEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]store.CacheEntry, 0, len(s.cache))
	for _, e := range s.cache {
		all = append(all, e)
	}
	// newest first, ties broken by key (same order as the SQL)
	sort.Slice(all, func(i, j int) bool {
		if !all[i].LastUsedAt.Equal(all[j].LastUsedAt) {
			return all[i].LastUsedAt.After(all[j].LastUsedAt)
		}
		return bytes.Compare(all[i].Key[:], all[j].Key[:]) < 0
	})
	var running int64
	out := []store.CacheEntry{}
	for _, e := range all {
		running += e.Bytes
		if running > maxBytes {
			delete(s.cache, e.Key)
			out = append(out, e)
		}
	}
	return out, nil
}

// ---- maintenance ----

// PurgeText implements store.MaintenanceStore.
func (s *Store) PurgeText(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, m := range s.sentences {
		purge := s.chapters[k].Status == store.ChapterDelivered || s.jobs[k.job].Status == store.JobCancelled
		if !purge {
			continue
		}
		for _, se := range m {
			if se.hasText {
				se.text, se.hasText = "", false
				n++
			}
		}
	}
	return n, nil
}

// DeleteJobsBefore implements store.MaintenanceStore.
func (s *Store) DeleteJobsBefore(_ context.Context, t time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, j := range s.jobs {
		old := j.UpdatedAt.Before(t)
		over := j.Status == store.JobDone || j.Status == store.JobCancelled || j.Status == store.JobOpen
		if old && over {
			s.deleteJobLocked(id)
			n++
		}
	}
	return n, nil
}
