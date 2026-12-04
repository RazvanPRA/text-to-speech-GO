package pgstore

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbq"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Lock order everywhere: the job row first (LockJob), then its sentences and
// chapters. Completions of one job are therefore serialized, so exactly one
// of them sees "no work left" and settles the chapter or finishes the job.

// ClaimNext implements store.QueueStore.
func (s *Store) ClaimNext(ctx context.Context, model string) (store.Claim, bool, error) {
	r, err := s.q.ClaimNext(ctx, model)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Claim{}, false, nil
	}
	if err != nil {
		return store.Claim{}, false, err
	}
	c := store.Claim{
		JobID: r.JobID, Chapter: int(r.Chapter), Idx: int(r.Idx), Attempt: int(r.Attempts),
		Model: r.Model, Voice: r.Voice, Lang: r.Lang,
	}
	copy(c.TextSHA1[:], r.TextSha1)
	if r.Text != nil {
		c.Text, c.HasText = *r.Text, true
	}
	return c, true, nil
}

//nolint:gosec // chapter, idx and attempt are bounded by protocol limits
func claimKey(c store.Claim) (ch, idx, attempt int32) {
	return int32(c.Chapter), int32(c.Idx), int32(c.Attempt)
}

// CompleteClaim implements store.QueueStore.
func (s *Store) CompleteClaim(ctx context.Context, c store.Claim, cacheKey [32]byte, durationMs int) (store.Settled, error) {
	ch, idx, attempt := claimKey(c)
	dur := int32(durationMs) //nolint:gosec // bounded
	var out store.Settled
	err := s.tx(ctx, func(q *dbq.Queries) error {
		if _, err := q.LockJob(ctx, c.JobID); err != nil {
			return notFound(err)
		}
		n, err := q.CompleteClaimed(ctx, dbq.CompleteClaimedParams{
			CacheKey: cacheKey[:], DurationMs: &dur, JobID: c.JobID, Chapter: ch, Idx: idx, Attempt: attempt,
		})
		if err != nil || n == 0 {
			return err
		}
		if err := q.BumpChapterDone(ctx, dbq.BumpChapterDoneParams{JobID: c.JobID, Idx: ch}); err != nil {
			return err
		}
		if err := q.BumpJobDone(ctx, c.JobID); err != nil {
			return err
		}
		out, err = settle(ctx, q, c.JobID, ch)
		return err
	})
	return out, err
}

// FailClaim implements store.QueueStore.
func (s *Store) FailClaim(ctx context.Context, c store.Claim, code string) (store.Settled, error) {
	ch, idx, attempt := claimKey(c)
	var out store.Settled
	err := s.tx(ctx, func(q *dbq.Queries) error {
		if _, err := q.LockJob(ctx, c.JobID); err != nil {
			return notFound(err)
		}
		n, err := q.FailClaimed(ctx, dbq.FailClaimedParams{
			ErrorCode: &code, JobID: c.JobID, Chapter: ch, Idx: idx, Attempt: attempt,
		})
		if err != nil || n == 0 {
			return err
		}
		if err := q.TouchJob(ctx, c.JobID); err != nil {
			return err
		}
		out, err = settle(ctx, q, c.JobID, ch)
		return err
	})
	return out, err
}

// settle runs under the job lock after one sentence of chapter finished.
func settle(ctx context.Context, q *dbq.Queries, jobID string, ch int32) (store.Settled, error) {
	out := store.Settled{Changed: true}
	work, err := q.ChapterWork(ctx, dbq.ChapterWorkParams{JobID: jobID, Chapter: ch})
	if err != nil {
		return out, err
	}
	if work.Open == 0 {
		st := store.ChapterReady
		if work.Done == 0 {
			st = store.ChapterFailed
		}
		n, err := q.SettleChapter(ctx, dbq.SettleChapterParams{Status: string(st), JobID: jobID, Idx: ch})
		if err != nil {
			return out, err
		}
		out.ChapterSettled = n > 0
	}
	open, err := q.JobOpenWork(ctx, jobID)
	if err != nil {
		return out, err
	}
	if open == 0 {
		n, err := q.FinishJob(ctx, jobID)
		if err != nil {
			return out, err
		}
		out.JobFinished = n > 0
	}
	c, err := q.GetChapter(ctx, dbq.GetChapterParams{JobID: jobID, Idx: ch})
	if err != nil {
		return out, err
	}
	j, err := q.GetJob(ctx, jobID)
	if err != nil {
		return out, err
	}
	out.ChapterDone, out.ChapterTotal = int(c.Done), int(c.SentenceCount)
	out.ChapterStatus = store.ChapterStatus(c.Status)
	out.JobDone, out.JobTotal = int(j.Done), int(j.Total)
	return out, nil
}

// RetryClaim implements store.QueueStore.
func (s *Store) RetryClaim(ctx context.Context, c store.Claim, code string, notBefore time.Time) (bool, error) {
	ch, idx, attempt := claimKey(c)
	n, err := s.q.RetryClaimed(ctx, dbq.RetryClaimedParams{
		NotBefore: &notBefore, ErrorCode: &code, JobID: c.JobID, Chapter: ch, Idx: idx, Attempt: attempt,
	})
	return n > 0, err
}

// ReleaseClaim implements store.QueueStore.
func (s *Store) ReleaseClaim(ctx context.Context, c store.Claim) (bool, error) {
	ch, idx, attempt := claimKey(c)
	var released bool
	err := s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.ReleaseClaimed(ctx, dbq.ReleaseClaimedParams{JobID: c.JobID, Chapter: ch, Idx: idx, Attempt: attempt})
		if err != nil || n == 0 {
			return err
		}
		released = true
		return q.NotifyQueue(ctx)
	})
	return released, err
}

// RecoverClaims implements store.QueueStore. It runs before any worker
// starts, so updating the sentences before locking their jobs is safe here.
func (s *Store) RecoverClaims(ctx context.Context, maxAttempts int) (int64, int64, error) {
	var requeued, failed int64
	err := s.tx(ctx, func(q *dbq.Queries) error {
		rows, err := q.FailOrphanClaims(ctx, int32(maxAttempts)) //nolint:gosec // small config value
		if err != nil {
			return err
		}
		failed = int64(len(rows))
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].JobID != rows[j].JobID {
				return rows[i].JobID < rows[j].JobID
			}
			return rows[i].Chapter < rows[j].Chapter
		})
		for i, r := range rows {
			if i > 0 && rows[i-1] == r {
				continue
			}
			if _, err := q.LockJob(ctx, r.JobID); err != nil {
				return err
			}
			if _, err := settle(ctx, q, r.JobID, r.Chapter); err != nil {
				return err
			}
		}
		requeued, err = q.RequeueOrphanClaims(ctx)
		if err != nil {
			return err
		}
		return q.NotifyQueue(ctx)
	})
	return requeued, failed, err
}

// BoostChapter implements store.QueueStore.
func (s *Store) BoostChapter(ctx context.Context, jobID string, chapter int, p store.Priority) error {
	if !p.Valid() {
		return store.ErrInvalidPriority
	}
	b := int16(p)
	return s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.BoostChapter(ctx, dbq.BoostChapterParams{Boost: &b, JobID: jobID, Idx: int32(chapter)}) //nolint:gosec // bounded
		if err != nil {
			return mapPgErr(err)
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return q.NotifyQueue(ctx)
	})
}
