// Package memstore is an in-memory store.Store for unit tests. It follows
// the same contract as pgstore (both pass storetest.Run).
package memstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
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
	sha1      [20]byte
	text      string
	hasText   bool
	status    string
	cacheKey  *[32]byte
	duration  int
	attempts  int
	errorCode string
	notBefore time.Time // zero: claimable now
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
	pairings  map[string]*pairing
	notify    func() // see OnNotify
}

type pairing struct {
	store.Pairing
	codeHash  []byte
	createdAt time.Time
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
		pairings:  map[string]*pairing{},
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
	for pid, p := range s.pairings {
		if p.DeviceID == id {
			delete(s.pairings, pid)
		}
	}
	return nil
}

// DeviceByID implements store.DeviceStore.
func (s *Store) DeviceByID(_ context.Context, id string) (store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return store.Device{}, store.ErrNotFound
	}
	return d, nil
}

// ---- pairing ----

// CreatePairing implements store.DeviceStore.
func (s *Store) CreatePairing(_ context.Context, codeHash []byte, expiresAt time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.pairings)
	p := &pairing{Pairing: store.Pairing{ID: newID(), ExpiresAt: expiresAt}, codeHash: bytes.Clone(codeHash), createdAt: s.now()}
	s.pairings[p.ID] = p
	return p.ID, nil
}

// RedeemPairing implements store.DeviceStore.
func (s *Store) RedeemPairing(_ context.Context, r store.PairRedeem) (store.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var live *pairing
	for _, p := range s.pairings {
		if p.DeviceID == "" && p.ExpiresAt.After(r.Now) && p.Failures < r.MaxFailures &&
			(live == nil || p.createdAt.After(live.createdAt)) {
			live = p
		}
	}
	if live == nil {
		return store.Device{}, store.ErrBadCode
	}
	if subtle.ConstantTimeCompare(live.codeHash, r.CodeHash) != 1 {
		live.Failures++
		return store.Device{}, store.ErrBadCode
	}
	for _, d := range s.devices {
		if bytes.Equal(d.TokenHash, r.TokenHash) {
			return store.Device{}, store.ErrConflict
		}
	}
	d := store.Device{ID: newID(), Name: r.Name, TokenHash: bytes.Clone(r.TokenHash), CreatedAt: s.now()}
	s.devices[d.ID] = d
	live.DeviceID = d.ID
	return d, nil
}

// GetPairing implements store.DeviceStore.
func (s *Store) GetPairing(_ context.Context, id string) (store.Pairing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pairings[id]
	if !ok {
		return store.Pairing{}, store.ErrNotFound
	}
	return p.Pairing, nil
}

// DeletePairing implements store.DeviceStore.
func (s *Store) DeletePairing(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pairings[id]; !ok {
		return store.ErrNotFound
	}
	delete(s.pairings, id)
	return nil
}

// ---- jobs ----

// CreateJob implements store.JobStore.
func (s *Store) CreateJob(_ context.Context, nj store.NewJob) (store.Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[nj.ID]; ok {
		if j.DeviceID != nj.DeviceID {
			return store.Job{}, false, store.ErrConflict
		}
		return j, false, nil
	}
	t := s.now()
	if nj.DeviceID != "" {
		if _, ok := s.devices[nj.DeviceID]; !ok {
			return store.Job{}, false, store.ErrNotFound
		}
		active, lastHour := 0, 0
		for _, j := range s.jobs {
			if j.DeviceID != nj.DeviceID {
				continue
			}
			if j.Status == store.JobOpen || j.Status == store.JobQueued {
				active++
			}
			if j.CreatedAt.After(t.Add(-time.Hour)) {
				lastHour++
			}
		}
		if q := nj.Quota; q.MaxActive > 0 && active >= q.MaxActive {
			return store.Job{}, false, store.ErrTooManyJobs
		}
		if q := nj.Quota; q.MaxPerHour > 0 && lastHour >= q.MaxPerHour {
			return store.Job{}, false, store.ErrJobRate
		}
	}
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
	for _, se := range in {
		if !store.ValidText(se.Text) {
			return store.ErrInvalidText
		}
	}
	j, ok := s.jobs[jobID]
	if !ok {
		return store.ErrNotFound
	}
	if j.Status != store.JobOpen {
		return store.ErrJobNotOpen
	}
	k := chapterKey{jobID, chapter}
	if c, ok := s.chapters[k]; ok && c.SentenceCount > 0 {
		return nil // a stored chapter never grows
	}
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
	s.touchJobLocked(jobID)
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
	t := s.now()
	for k, c := range s.chapters {
		if k.job == jobID && c.SentenceCount == 0 && c.Status == store.ChapterPending {
			c.Status, c.ReadyAt = store.ChapterReady, &t
			s.chapters[k] = c
		}
	}
	if total == 0 {
		j.Status = store.JobDone
		s.jobs[jobID] = j
	}
	s.notifyLocked()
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
	if j.Status != store.JobOpen && j.Status != store.JobQueued {
		return nil // done or already cancelled: nothing to do
	}
	j.Status, j.UpdatedAt = store.JobCancelled, s.now()
	s.jobs[jobID] = j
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
		out = append(out, store.Sentence{Idx: idx, TextSHA1: se.sha1, Text: se.text, HasText: se.hasText, Status: se.status,
			Attempts: se.attempts, ErrorCode: se.errorCode})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Idx < out[b].Idx })
	return out, nil
}

// ChapterAudio implements store.JobStore.
func (s *Store) ChapterAudio(_ context.Context, jobID string, chapter int) ([]store.SentenceAudio, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.SentenceAudio{}
	for idx, se := range s.sentences[chapterKey{jobID, chapter}] {
		sa := store.SentenceAudio{Idx: idx, TextSHA1: se.sha1, Status: se.status, ErrorCode: se.errorCode, DurationMs: se.duration}
		if se.status == "done" && se.cacheKey != nil {
			sa.CacheKey, sa.HasAudio = *se.cacheKey, true
		}
		out = append(out, sa)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Idx < out[b].Idx })
	return out, nil
}

// UndeliveredChapters implements store.JobStore.
func (s *Store) UndeliveredChapters(_ context.Context, deviceID string) ([]store.ChapterRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type row struct {
		ref   store.ChapterRef
		ready time.Time
	}
	var rows []row
	for k, c := range s.chapters {
		j := s.jobs[k.job]
		if j.DeviceID != deviceID || (j.Status != store.JobQueued && j.Status != store.JobDone) {
			continue
		}
		if (c.Status != store.ChapterReady && c.Status != store.ChapterFailed) || c.DeliveredAt != nil {
			continue
		}
		var ready time.Time
		if c.ReadyAt != nil {
			ready = *c.ReadyAt
		}
		rows = append(rows, row{store.ChapterRef{JobID: k.job, Chapter: k.idx, Status: c.Status, SentenceCount: c.SentenceCount}, ready})
	}
	sort.Slice(rows, func(a, b int) bool {
		x, y := rows[a], rows[b]
		if !x.ready.Equal(y.ready) {
			return x.ready.Before(y.ready)
		}
		if x.ref.JobID != y.ref.JobID {
			return x.ref.JobID < y.ref.JobID
		}
		return x.ref.Chapter < y.ref.Chapter
	})
	out := make([]store.ChapterRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ref)
	}
	return out, nil
}

// CountActiveJobs implements store.JobStore.
func (s *Store) CountActiveJobs(_ context.Context, deviceID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, j := range s.jobs {
		if j.DeviceID == deviceID && (j.Status == store.JobOpen || j.Status == store.JobQueued) {
			n++
		}
	}
	return n, nil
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
	s.touchJobLocked(jobID)
	return true, nil
}

// MarkChapterDelivered implements store.JobStore.
func (s *Store) MarkChapterDelivered(_ context.Context, jobID string, chapter int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chapterKey{jobID, chapter}
	c, ok := s.chapters[k]
	if !ok || (c.Status != store.ChapterReady && c.Status != store.ChapterFailed) || c.DeliveredAt != nil {
		return false, nil
	}
	t := s.now()
	c.DeliveredAt = &t
	if c.Status == store.ChapterReady {
		c.Status = store.ChapterDelivered
	}
	s.chapters[k] = c
	for _, se := range s.sentences[k] {
		se.text, se.hasText = "", false
	}
	s.touchJobLocked(jobID)
	return true, nil
}

// CompleteSentence implements store.JobStore.
func (s *Store) CompleteSentence(_ context.Context, jobID string, chapter, idx int, cacheKey [32]byte, durationMs int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chapterKey{jobID, chapter}
	se, ok := s.sentences[k][idx]
	if !ok || (se.status != "pending" && se.status != "synth") {
		return false, nil
	}
	key := cacheKey
	se.status, se.cacheKey, se.duration = "done", &key, durationMs
	c := s.chapters[k]
	c.Done++
	if c.Status == store.ChapterPending {
		c.Status = store.ChapterSynth
	}
	s.chapters[k] = c
	j := s.jobs[jobID]
	j.Done++
	s.jobs[jobID] = j
	s.touchJobLocked(jobID)
	return true, nil
}

func (s *Store) touchJobLocked(id string) {
	if j, ok := s.jobs[id]; ok {
		j.UpdatedAt = s.now()
		s.jobs[id] = j
	}
}

// pinnedLocked reports whether undelivered work still needs this audio.
func (s *Store) pinnedLocked(key [32]byte) bool {
	for k, m := range s.sentences {
		if s.chapters[k].Status == store.ChapterDelivered {
			continue
		}
		for _, se := range m {
			if se.cacheKey != nil && *se.cacheKey == key {
				return true
			}
		}
	}
	return false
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

// EvictionCandidates implements store.CacheStore.
func (s *Store) EvictionCandidates(_ context.Context, maxBytes int64) ([]store.CacheEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pinned int64
	free := make([]store.CacheEntry, 0, len(s.cache))
	for _, e := range s.cache {
		if s.pinnedLocked(e.Key) {
			pinned += e.Bytes
			continue
		}
		free = append(free, e)
	}
	// newest first, ties broken by key (same order as the SQL)
	sort.Slice(free, func(i, j int) bool {
		if !free[i].LastUsedAt.Equal(free[j].LastUsedAt) {
			return free[i].LastUsedAt.After(free[j].LastUsedAt)
		}
		return bytes.Compare(free[i].Key[:], free[j].Key[:]) < 0
	})
	running := pinned
	out := []store.CacheEntry{}
	for _, e := range free {
		running += e.Bytes
		if running > maxBytes {
			out = append(out, e)
		}
	}
	// oldest first, like the SQL
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// DeleteCacheEntry implements store.CacheStore.
func (s *Store) DeleteCacheEntry(_ context.Context, key [32]byte, lastUsedAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok || !e.LastUsedAt.Equal(lastUsedAt) || s.pinnedLocked(key) {
		return false, nil
	}
	delete(s.cache, key)
	return true, nil
}

// ---- maintenance ----

// PurgeText implements store.MaintenanceStore.
func (s *Store) PurgeText(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, m := range s.sentences {
		c := s.chapters[k]
		purge := c.Status == store.ChapterDelivered || c.DeliveredAt != nil || s.jobs[k.job].Status == store.JobCancelled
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
		over := j.Status == store.JobCancelled || j.Status == store.JobOpen ||
			(j.Status == store.JobDone && !s.hasUndeliveredLocked(id))
		if old && over {
			s.deleteJobLocked(id)
			n++
		}
	}
	return n, nil
}

func (s *Store) hasUndeliveredLocked(jobID string) bool {
	for k, c := range s.chapters {
		if k.job == jobID && (c.Status == store.ChapterPending || c.Status == store.ChapterSynth || c.Status == store.ChapterReady ||
			(c.Status == store.ChapterFailed && c.DeliveredAt == nil)) {
			return true
		}
	}
	return false
}

// FinishJob implements store.JobStore.
func (s *Store) FinishJob(_ context.Context, jobID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok || j.Status != store.JobQueued {
		return false, nil
	}
	j.Status, j.UpdatedAt = store.JobDone, s.now()
	s.jobs[jobID] = j
	return true, nil
}

// ExpireIdle implements store.MaintenanceStore.
func (s *Store) ExpireIdle(_ context.Context, t time.Time) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var jobs, text int64
	for id, j := range s.jobs {
		if j.Status != store.JobQueued || !j.UpdatedAt.Before(t) {
			continue
		}
		j.Status, j.UpdatedAt = store.JobCancelled, s.now()
		s.jobs[id] = j
		jobs++
		for k, m := range s.sentences {
			if k.job != id {
				continue
			}
			for _, se := range m {
				if se.status == "pending" || se.status == "synth" {
					se.status = "cancelled"
				}
				se.text, se.hasText = "", false
				text++
			}
		}
	}
	for k, c := range s.chapters {
		if c.Status != store.ChapterReady || c.ReadyAt == nil || !c.ReadyAt.Before(t) {
			continue
		}
		for _, se := range s.sentences[k] {
			if se.hasText {
				se.text, se.hasText = "", false
				text++
			}
		}
	}
	return jobs, text, nil
}
