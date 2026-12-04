// Package pgstore implements store.Store on Postgres through sqlc queries.
package pgstore

import (
	"context"
	"crypto/subtle"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbq"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Store is the Postgres store.
type Store struct {
	pool *pgxpool.Pool
	q    *dbq.Queries
}

var _ store.Store = (*Store)(nil)

// New wraps an open, migrated pool. Close does not close the pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: dbq.New(pool)}
}

// Close implements store.Store (the pool is owned by the caller).
func (s *Store) Close() {}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

// mapPgErr turns constraint violations into store errors.
func mapPgErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23503": // foreign_key_violation
			return store.ErrNotFound
		case "23505": // unique_violation
			return store.ErrConflict
		}
	}
	return err
}

func (s *Store) tx(ctx context.Context, f func(q *dbq.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return f(s.q.WithTx(tx))
	})
}

// ---- devices ----

func toDevice(d dbq.Device) store.Device {
	return store.Device{ID: d.ID, Name: d.Name, TokenHash: d.TokenHash, CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt}
}

// CreateDevice implements store.DeviceStore.
func (s *Store) CreateDevice(ctx context.Context, name string, tokenHash []byte) (store.Device, error) {
	d, err := s.q.CreateDevice(ctx, dbq.CreateDeviceParams{Name: name, TokenHash: tokenHash})
	if err != nil {
		return store.Device{}, mapPgErr(err)
	}
	return toDevice(d), nil
}

// DeviceByTokenHash implements store.DeviceStore.
func (s *Store) DeviceByTokenHash(ctx context.Context, tokenHash []byte) (store.Device, error) {
	d, err := s.q.DeviceByTokenHash(ctx, tokenHash)
	if err != nil {
		return store.Device{}, notFound(err)
	}
	return toDevice(d), nil
}

// TouchDevice implements store.DeviceStore.
func (s *Store) TouchDevice(ctx context.Context, id string) error {
	n, err := s.q.TouchDevice(ctx, id)
	if err == nil && n == 0 {
		return store.ErrNotFound
	}
	return err
}

// ListDevices implements store.DeviceStore.
func (s *Store) ListDevices(ctx context.Context) ([]store.Device, error) {
	rows, err := s.q.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.Device, 0, len(rows))
	for _, d := range rows {
		out = append(out, toDevice(d))
	}
	return out, nil
}

// DeleteDevice implements store.DeviceStore. The NOTIFY is delivered on
// commit, so servers in other processes drop the device's connection.
func (s *Store) DeleteDevice(ctx context.Context, id string) error {
	return s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.DeleteDevice(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return q.NotifyDevices(ctx)
	})
}

// DeviceByID implements store.DeviceStore.
func (s *Store) DeviceByID(ctx context.Context, id string) (store.Device, error) {
	d, err := s.q.DeviceByID(ctx, id)
	if err != nil {
		return store.Device{}, notFound(err)
	}
	return toDevice(d), nil
}

// ---- pairing ----

// CreatePairing implements store.DeviceStore.
func (s *Store) CreatePairing(ctx context.Context, codeHash []byte, expiresAt time.Time) (string, error) {
	var id string
	err := s.tx(ctx, func(q *dbq.Queries) error {
		if err := q.DeleteAllPairings(ctx); err != nil {
			return err
		}
		var err error
		id, err = q.InsertPairing(ctx, dbq.InsertPairingParams{CodeHash: codeHash, ExpiresAt: expiresAt})
		return err
	})
	return id, err
}

// RedeemPairing implements store.DeviceStore. A wrong code must still
// commit its failure count, so the miss is reported after the transaction.
func (s *Store) RedeemPairing(ctx context.Context, r store.PairRedeem) (store.Device, error) {
	var d store.Device
	miss := false
	err := s.tx(ctx, func(q *dbq.Queries) error {
		p, err := q.LockLivePairing(ctx, dbq.LockLivePairingParams{Now: r.Now, MaxFailures: int32(r.MaxFailures)}) //nolint:gosec // small config value
		if errors.Is(err, pgx.ErrNoRows) {
			miss = true
			return nil
		}
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(p.CodeHash, r.CodeHash) != 1 {
			miss = true
			return q.CountPairingFailure(ctx, p.ID)
		}
		row, err := q.CreateDevice(ctx, dbq.CreateDeviceParams{Name: r.Name, TokenHash: r.TokenHash})
		if err != nil {
			return mapPgErr(err)
		}
		d = toDevice(row)
		return q.UsePairing(ctx, dbq.UsePairingParams{ID: p.ID, DeviceID: &d.ID})
	})
	if err != nil {
		return store.Device{}, err
	}
	if miss {
		return store.Device{}, store.ErrBadCode
	}
	return d, nil
}

// GetPairing implements store.DeviceStore.
func (s *Store) GetPairing(ctx context.Context, id string) (store.Pairing, error) {
	p, err := s.q.GetPairing(ctx, id)
	if err != nil {
		return store.Pairing{}, notFound(err)
	}
	out := store.Pairing{ID: p.ID, ExpiresAt: p.ExpiresAt, Failures: int(p.Failures)}
	if p.DeviceID != nil {
		out.DeviceID = *p.DeviceID
	}
	return out, nil
}

// DeletePairing implements store.DeviceStore.
func (s *Store) DeletePairing(ctx context.Context, id string) error {
	n, err := s.q.DeletePairing(ctx, id)
	if err == nil && n == 0 {
		return store.ErrNotFound
	}
	return err
}

// ---- jobs ----

func toJob(j dbq.Job) store.Job {
	out := store.Job{
		ID: j.ID, BookID: j.BookID, Model: j.Model, Voice: j.Voice, Lang: j.Lang,
		Priority: store.Priority(j.Priority), Status: store.JobStatus(j.Status),
		ChapterCount: int(j.ChapterCount), Total: int(j.Total), Done: int(j.Done),
		CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt,
	}
	if j.DeviceID != nil {
		out.DeviceID = *j.DeviceID
	}
	return out
}

func toChapter(c dbq.Chapter) store.Chapter {
	out := store.Chapter{
		JobID: c.JobID, Idx: int(c.Idx), Status: store.ChapterStatus(c.Status),
		SentenceCount: int(c.SentenceCount), Done: int(c.Done), Bytes: c.Bytes,
		ReadyAt: c.ReadyAt, DeliveredAt: c.DeliveredAt,
	}
	if c.Boost != nil {
		b := store.Priority(*c.Boost)
		out.Boost = &b
	}
	return out
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// CreateJob implements store.JobStore. For a device, the device row is
// locked first, so two connections of one device cannot both pass the quota.
func (s *Store) CreateJob(ctx context.Context, nj store.NewJob) (store.Job, bool, error) {
	var (
		out     store.Job
		created bool
	)
	err := s.tx(ctx, func(q *dbq.Queries) error {
		if nj.DeviceID != "" {
			if _, err := q.LockDevice(ctx, nj.DeviceID); err != nil {
				return notFound(err)
			}
		}
		existing, err := q.GetJob(ctx, nj.ID)
		if err == nil {
			if toJob(existing).DeviceID != nj.DeviceID {
				return store.ErrConflict
			}
			out = toJob(existing)
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if nj.DeviceID != "" {
			if err := checkQuota(ctx, q, nj.DeviceID, nj.Quota); err != nil {
				return err
			}
		}
		j, err := q.InsertJob(ctx, dbq.InsertJobParams{
			ID: nj.ID, DeviceID: optString(nj.DeviceID), BookID: nj.BookID, Model: nj.Model,
			Voice: nj.Voice, Lang: nj.Lang, Priority: int16(nj.Priority), ChapterCount: int32(nj.ChapterCount), //nolint:gosec // bounded by protocol limits
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// Another device (or an unbound job) took the id in the meantime.
			return store.ErrConflict
		}
		if err != nil {
			return mapPgErr(err)
		}
		out, created = toJob(j), true
		return nil
	})
	if err != nil {
		return store.Job{}, false, err
	}
	return out, created, nil
}

func checkQuota(ctx context.Context, q *dbq.Queries, deviceID string, quota store.Quota) error {
	if quota.MaxActive > 0 {
		n, err := q.CountActiveJobs(ctx, &deviceID)
		if err != nil {
			return err
		}
		if int(n) >= quota.MaxActive {
			return store.ErrTooManyJobs
		}
	}
	if quota.MaxPerHour > 0 {
		n, err := q.CountJobsLastHour(ctx, &deviceID)
		if err != nil {
			return err
		}
		if int(n) >= quota.MaxPerHour {
			return store.ErrJobRate
		}
	}
	return nil
}

// GetJob implements store.JobStore.
func (s *Store) GetJob(ctx context.Context, id string) (store.Job, error) {
	j, err := s.q.GetJob(ctx, id)
	if err != nil {
		return store.Job{}, notFound(err)
	}
	return toJob(j), nil
}

// AddChapter implements store.JobStore.
func (s *Store) AddChapter(ctx context.Context, jobID string, chapter int, sentences []store.SentenceInput) error {
	idxs := make([]int32, len(sentences))
	sha1s := make([][]byte, len(sentences))
	texts := make([]string, len(sentences))
	for i, in := range sentences {
		if !store.ValidText(in.Text) {
			return store.ErrInvalidText
		}
		h := store.TextSHA1(in.Text)
		idxs[i], sha1s[i], texts[i] = int32(in.Idx), h[:], in.Text //nolint:gosec // bounded by protocol limits
	}
	ch := int32(chapter) //nolint:gosec // bounded by protocol limits
	return s.tx(ctx, func(q *dbq.Queries) error {
		j, err := q.LockJob(ctx, jobID)
		if err != nil {
			return notFound(err)
		}
		if j.Status != string(store.JobOpen) {
			return store.ErrJobNotOpen
		}
		// A stored chapter never grows: a resend with more sentences cannot
		// slip text past the per-job limit the hub checks.
		if c, err := q.GetChapter(ctx, dbq.GetChapterParams{JobID: jobID, Idx: ch}); err == nil && c.SentenceCount > 0 {
			return nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := q.InsertChapter(ctx, dbq.InsertChapterParams{JobID: jobID, Idx: ch}); err != nil {
			return err
		}
		if _, err := q.InsertSentences(ctx, dbq.InsertSentencesParams{
			JobID: jobID, Chapter: ch, Idxs: idxs, Sha1s: sha1s, Texts: texts,
		}); err != nil {
			return err
		}
		if err := q.RefreshChapterCount(ctx, dbq.RefreshChapterCountParams{JobID: jobID, Idx: ch}); err != nil {
			return err
		}
		return q.TouchJob(ctx, jobID)
	})
}

// CloseJob implements store.JobStore.
func (s *Store) CloseJob(ctx context.Context, jobID string) (store.Job, error) {
	var closed dbq.Job
	err := s.tx(ctx, func(q *dbq.Queries) error {
		j, err := q.CloseJob(ctx, jobID)
		if err != nil {
			return err
		}
		if err := q.SettleEmptyChapters(ctx, jobID); err != nil {
			return err
		}
		if j.Total == 0 {
			if _, err := q.FinishJob(ctx, jobID); err != nil {
				return err
			}
			j.Status = string(store.JobDone)
		}
		closed = j
		return q.NotifyQueue(ctx)
	})
	if err == nil {
		return toJob(closed), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.Job{}, err
	}
	existing, err := s.GetJob(ctx, jobID)
	if err != nil {
		return store.Job{}, err
	}
	return existing, store.ErrJobNotOpen
}

// CancelJob implements store.JobStore.
func (s *Store) CancelJob(ctx context.Context, jobID string) error {
	if _, err := s.GetJob(ctx, jobID); err != nil {
		return err
	}
	return s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.CancelJob(ctx, jobID)
		if err != nil || n == 0 { // done or already cancelled: nothing to do
			return err
		}
		return q.CancelJobSentences(ctx, jobID)
	})
}

// ListJobsByDevice implements store.JobStore ("" lists unbound jobs).
func (s *Store) ListJobsByDevice(ctx context.Context, deviceID string) ([]store.Job, error) {
	rows, err := s.q.ListJobsByDevice(ctx, optString(deviceID))
	if err != nil {
		return nil, err
	}
	out := make([]store.Job, 0, len(rows))
	for _, j := range rows {
		out = append(out, toJob(j))
	}
	return out, nil
}

// ListChapters implements store.JobStore.
func (s *Store) ListChapters(ctx context.Context, jobID string) ([]store.Chapter, error) {
	rows, err := s.q.ListChapters(ctx, jobID)
	if err != nil {
		return nil, err
	}
	out := make([]store.Chapter, 0, len(rows))
	for _, c := range rows {
		out = append(out, toChapter(c))
	}
	return out, nil
}

// ChapterSentences implements store.JobStore.
func (s *Store) ChapterSentences(ctx context.Context, jobID string, chapter int) ([]store.Sentence, error) {
	rows, err := s.q.ChapterTexts(ctx, dbq.ChapterTextsParams{JobID: jobID, Chapter: int32(chapter)}) //nolint:gosec // bounded
	if err != nil {
		return nil, err
	}
	out := make([]store.Sentence, 0, len(rows))
	for _, r := range rows {
		se := store.Sentence{Idx: int(r.Idx), Status: r.Status, Attempts: int(r.Attempts)}
		if r.ErrorCode != nil {
			se.ErrorCode = *r.ErrorCode
		}
		copy(se.TextSHA1[:], r.TextSha1)
		if r.Text != nil {
			se.Text, se.HasText = *r.Text, true
		}
		out = append(out, se)
	}
	return out, nil
}

// ChapterAudio implements store.JobStore.
func (s *Store) ChapterAudio(ctx context.Context, jobID string, chapter int) ([]store.SentenceAudio, error) {
	rows, err := s.q.ChapterAudio(ctx, dbq.ChapterAudioParams{JobID: jobID, Chapter: int32(chapter)}) //nolint:gosec // bounded
	if err != nil {
		return nil, err
	}
	out := make([]store.SentenceAudio, 0, len(rows))
	for _, r := range rows {
		sa := store.SentenceAudio{Idx: int(r.Idx), Status: r.Status}
		copy(sa.TextSHA1[:], r.TextSha1)
		if r.ErrorCode != nil {
			sa.ErrorCode = *r.ErrorCode
		}
		if r.Status == "done" && len(r.CacheKey) == len(sa.CacheKey) {
			copy(sa.CacheKey[:], r.CacheKey)
			sa.HasAudio = true
		}
		if r.DurationMs != nil {
			sa.DurationMs = int(*r.DurationMs)
		}
		out = append(out, sa)
	}
	return out, nil
}

// UndeliveredChapters implements store.JobStore.
func (s *Store) UndeliveredChapters(ctx context.Context, deviceID string) ([]store.ChapterRef, error) {
	rows, err := s.q.UndeliveredChapters(ctx, &deviceID)
	if err != nil {
		return nil, err
	}
	out := make([]store.ChapterRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.ChapterRef{
			JobID: r.JobID, Chapter: int(r.Idx), Status: store.ChapterStatus(r.Status), SentenceCount: int(r.SentenceCount),
		})
	}
	return out, nil
}

// CountActiveJobs implements store.JobStore.
func (s *Store) CountActiveJobs(ctx context.Context, deviceID string) (int, error) {
	n, err := s.q.CountActiveJobs(ctx, &deviceID)
	return int(n), err
}

// MarkChapterReady implements store.JobStore.
func (s *Store) MarkChapterReady(ctx context.Context, jobID string, chapter int) (bool, error) {
	var changed bool
	err := s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.MarkChapterReady(ctx, dbq.MarkChapterReadyParams{JobID: jobID, Idx: int32(chapter)}) //nolint:gosec // bounded
		if err != nil || n == 0 {
			return err
		}
		changed = true
		return q.TouchJob(ctx, jobID)
	})
	return changed, err
}

// CompleteSentence implements store.JobStore.
func (s *Store) CompleteSentence(ctx context.Context, jobID string, chapter, idx int, cacheKey [32]byte, durationMs int) (bool, error) {
	ch := int32(chapter)     //nolint:gosec // bounded
	dur := int32(durationMs) //nolint:gosec // bounded
	var changed bool
	err := s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.CompleteSentence(ctx, dbq.CompleteSentenceParams{
			CacheKey: cacheKey[:], DurationMs: &dur, JobID: jobID, Chapter: ch, Idx: int32(idx), //nolint:gosec // bounded
		})
		if err != nil || n == 0 {
			return err
		}
		changed = true
		if err := q.BumpChapterDone(ctx, dbq.BumpChapterDoneParams{JobID: jobID, Idx: ch}); err != nil {
			return err
		}
		return q.BumpJobDone(ctx, jobID)
	})
	return changed, err
}

// MarkChapterDelivered implements store.JobStore.
func (s *Store) MarkChapterDelivered(ctx context.Context, jobID string, chapter int) (bool, error) {
	ch := int32(chapter) //nolint:gosec // bounded
	var changed bool
	err := s.tx(ctx, func(q *dbq.Queries) error {
		n, err := q.MarkChapterDelivered(ctx, dbq.MarkChapterDeliveredParams{JobID: jobID, Idx: ch})
		if err != nil || n == 0 {
			return err
		}
		changed = true
		if err := q.PurgeChapterText(ctx, dbq.PurgeChapterTextParams{JobID: jobID, Chapter: ch}); err != nil {
			return err
		}
		return q.TouchJob(ctx, jobID)
	})
	return changed, err
}

// ---- audio cache ----

func toEntry(c dbq.AudioCache) store.CacheEntry {
	e := store.CacheEntry{
		Path: c.Path, Bytes: c.Bytes, SampleRate: int(c.SampleRate), DurationMs: int(c.DurationMs),
		Format: c.Format, LastUsedAt: c.LastUsedAt,
	}
	copy(e.Key[:], c.Key)
	return e
}

// GetCache implements store.CacheStore.
func (s *Store) GetCache(ctx context.Context, key [32]byte) (store.CacheEntry, error) {
	c, err := s.q.TouchCache(ctx, key[:])
	if err != nil {
		return store.CacheEntry{}, notFound(err)
	}
	return toEntry(c), nil
}

// PutCache implements store.CacheStore.
func (s *Store) PutCache(ctx context.Context, e store.CacheEntry) error {
	return s.q.PutCache(ctx, dbq.PutCacheParams{
		Key: e.Key[:], Path: e.Path, Bytes: e.Bytes,
		SampleRate: int32(e.SampleRate), DurationMs: int32(e.DurationMs), Format: e.Format, //nolint:gosec // bounded
	})
}

// CacheTotalBytes implements store.CacheStore.
func (s *Store) CacheTotalBytes(ctx context.Context) (int64, error) {
	return s.q.CacheTotalBytes(ctx)
}

// EvictionCandidates implements store.CacheStore.
func (s *Store) EvictionCandidates(ctx context.Context, maxBytes int64) ([]store.CacheEntry, error) {
	rows, err := s.q.EvictionCandidates(ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	out := make([]store.CacheEntry, 0, len(rows))
	for _, c := range rows {
		out = append(out, toEntry(dbq.AudioCache(c)))
	}
	return out, nil
}

// DeleteCacheEntry implements store.CacheStore.
func (s *Store) DeleteCacheEntry(ctx context.Context, key [32]byte, lastUsedAt time.Time) (bool, error) {
	n, err := s.q.DeleteCacheEntry(ctx, dbq.DeleteCacheEntryParams{Key: key[:], LastUsedAt: lastUsedAt})
	return n > 0, err
}

// ---- maintenance ----

// PurgeText implements store.MaintenanceStore.
func (s *Store) PurgeText(ctx context.Context) (int64, error) {
	a, err := s.q.PurgeDeliveredText(ctx)
	if err != nil {
		return 0, err
	}
	b, err := s.q.PurgeCancelledText(ctx)
	return a + b, err
}

// DeleteJobsBefore implements store.MaintenanceStore.
func (s *Store) DeleteJobsBefore(ctx context.Context, t time.Time) (int64, error) {
	return s.q.DeleteJobsBefore(ctx, t)
}

// FinishJob implements store.JobStore.
func (s *Store) FinishJob(ctx context.Context, jobID string) (bool, error) {
	n, err := s.q.FinishJob(ctx, jobID)
	return n > 0, err
}

// ExpireIdle implements store.MaintenanceStore.
func (s *Store) ExpireIdle(ctx context.Context, t time.Time) (int64, int64, error) {
	var jobs, text int64
	err := s.tx(ctx, func(q *dbq.Queries) error {
		r, err := q.ExpireQueuedJobs(ctx, t)
		if err != nil {
			return err
		}
		n, err := q.PurgeStaleReadyText(ctx, &t)
		jobs, text = r.Jobs, r.Sentences+n
		return err
	})
	return jobs, text, err
}
