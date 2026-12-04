package memstore

import (
	"context"
	"sort"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// OnNotify sets the function called where pgstore sends NOTIFY abv_queue
// (closed job, boost, release, recovery). It must not block or call the store.
func (s *Store) OnNotify(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notify = f
}

func (s *Store) notifyLocked() {
	if s.notify != nil {
		s.notify()
	}
}

type candidate struct {
	k       chapterKey
	idx     int
	prio    store.Priority
	created time.Time
}

// ClaimNext implements store.QueueStore.
func (s *Store) ClaimNext(_ context.Context, model string) (store.Claim, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var cands []candidate
	for k, m := range s.sentences {
		j := s.jobs[k.job]
		if j.Status != store.JobQueued || j.Model != model {
			continue
		}
		prio := j.Priority
		if b := s.chapters[k].Boost; b != nil {
			prio = *b
		}
		for idx, se := range m {
			if se.status == "pending" && !se.notBefore.After(now) {
				cands = append(cands, candidate{k: k, idx: idx, prio: prio, created: j.CreatedAt})
			}
		}
	}
	if len(cands) == 0 {
		return store.Claim{}, false, nil
	}
	sort.Slice(cands, func(a, b int) bool { // same order as the SQL
		x, y := cands[a], cands[b]
		switch {
		case x.prio != y.prio:
			return x.prio < y.prio
		case !x.created.Equal(y.created):
			return x.created.Before(y.created)
		case x.k.job != y.k.job:
			return x.k.job < y.k.job
		case x.k.idx != y.k.idx:
			return x.k.idx < y.k.idx
		}
		return x.idx < y.idx
	})
	best := cands[0]
	se := s.sentences[best.k][best.idx]
	se.status, se.notBefore = "synth", time.Time{}
	se.attempts++
	j := s.jobs[best.k.job]
	return store.Claim{
		JobID: best.k.job, Chapter: best.k.idx, Idx: best.idx, Attempt: se.attempts,
		Text: se.text, HasText: se.hasText, TextSHA1: se.sha1,
		Model: j.Model, Voice: j.Voice, Lang: j.Lang,
	}, true, nil
}

// claimedLocked returns the sentence of c if c is still its current claim.
func (s *Store) claimedLocked(c store.Claim) *sentence {
	se, ok := s.sentences[chapterKey{c.JobID, c.Chapter}][c.Idx]
	if !ok || se.status != "synth" || se.attempts != c.Attempt {
		return nil
	}
	return se
}

// CompleteClaim implements store.QueueStore.
func (s *Store) CompleteClaim(_ context.Context, c store.Claim, cacheKey [32]byte, durationMs int) (store.Settled, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.claimedLocked(c)
	if se == nil {
		return store.Settled{}, nil
	}
	key := cacheKey
	se.status, se.cacheKey, se.errorCode, se.duration = "done", &key, "", durationMs
	k := chapterKey{c.JobID, c.Chapter}
	ch := s.chapters[k]
	ch.Done++
	if ch.Status == store.ChapterPending {
		ch.Status = store.ChapterSynth
	}
	s.chapters[k] = ch
	j := s.jobs[c.JobID]
	j.Done++
	s.jobs[c.JobID] = j
	s.touchJobLocked(c.JobID)
	return s.settleLocked(k), nil
}

// FailClaim implements store.QueueStore.
func (s *Store) FailClaim(_ context.Context, c store.Claim, code string) (store.Settled, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.claimedLocked(c)
	if se == nil {
		return store.Settled{}, nil
	}
	se.status, se.errorCode, se.text, se.hasText = "failed", code, "", false
	s.touchJobLocked(c.JobID)
	return s.settleLocked(chapterKey{c.JobID, c.Chapter}), nil
}

func (s *Store) settleLocked(k chapterKey) store.Settled {
	out := store.Settled{Changed: true}
	open, done := 0, 0
	for _, se := range s.sentences[k] {
		switch se.status {
		case "pending", "synth":
			open++
		case "done":
			done++
		}
	}
	ch := s.chapters[k]
	if open == 0 && (ch.Status == store.ChapterPending || ch.Status == store.ChapterSynth) {
		t := s.now()
		ch.Status, ch.ReadyAt = store.ChapterReady, &t
		if done == 0 {
			ch.Status = store.ChapterFailed
		}
		s.chapters[k] = ch
		out.ChapterSettled = true
	}
	j := s.jobs[k.job]
	if j.Status == store.JobQueued && !s.hasOpenWorkLocked(k.job) {
		j.Status, j.UpdatedAt = store.JobDone, s.now()
		s.jobs[k.job] = j
		out.JobFinished = true
	}
	out.ChapterDone, out.ChapterTotal, out.ChapterStatus = ch.Done, ch.SentenceCount, ch.Status
	out.JobDone, out.JobTotal = j.Done, j.Total
	return out
}

func (s *Store) hasOpenWorkLocked(jobID string) bool {
	for k, m := range s.sentences {
		if k.job != jobID {
			continue
		}
		for _, se := range m {
			if se.status == "pending" || se.status == "synth" {
				return true
			}
		}
	}
	return false
}

// RetryClaim implements store.QueueStore.
func (s *Store) RetryClaim(_ context.Context, c store.Claim, code string, notBefore time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.claimedLocked(c)
	if se == nil {
		return false, nil
	}
	se.status, se.errorCode, se.notBefore = "pending", code, notBefore
	return true, nil
}

// ReleaseClaim implements store.QueueStore.
func (s *Store) ReleaseClaim(_ context.Context, c store.Claim) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	se := s.claimedLocked(c)
	if se == nil {
		return false, nil
	}
	se.status = "pending"
	se.attempts--
	s.notifyLocked()
	return true, nil
}

// RecoverClaims implements store.QueueStore.
func (s *Store) RecoverClaims(_ context.Context, maxAttempts int) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var requeued, failed int64
	settle := map[chapterKey]bool{}
	for k, m := range s.sentences {
		for _, se := range m {
			if se.status != "synth" {
				continue
			}
			if se.attempts >= maxAttempts {
				se.status, se.errorCode, se.text, se.hasText = "failed", "crashed", "", false
				settle[k] = true
				failed++
				continue
			}
			se.status = "pending"
			requeued++
		}
	}
	for k := range settle {
		s.settleLocked(k)
	}
	s.notifyLocked()
	return requeued, failed, nil
}

// BoostChapter implements store.QueueStore.
func (s *Store) BoostChapter(_ context.Context, jobID string, chapter int, p store.Priority) error {
	if !p.Valid() {
		return store.ErrInvalidPriority
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chapterKey{jobID, chapter}
	c, ok := s.chapters[k]
	if !ok {
		return store.ErrNotFound
	}
	c.Boost = &p
	s.chapters[k] = c
	s.notifyLocked()
	return nil
}
