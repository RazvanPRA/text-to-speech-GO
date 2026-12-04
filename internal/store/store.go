// Package store defines the persistence contract for the whole process:
// devices, jobs, chapters, sentences and the audio cache. pgstore implements
// it on Postgres; memstore is an in-memory fake with the same behaviour
// (both pass storetest.Run).
package store

import (
	"context"
	"crypto/sha1" //nolint:gosec // SHA-1 of the text is the phone's cache key, not a security primitive
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

// Errors returned by every implementation.
var (
	ErrNotFound   = errors.New("not found")
	ErrJobNotOpen = errors.New("job is not open")
	ErrConflict   = errors.New("conflict")
	// ErrInvalidText rejects sentences that are not valid UTF-8 or contain NUL.
	ErrInvalidText = errors.New("invalid sentence text")
	// ErrInvalidPriority rejects a priority outside now..prepare.
	ErrInvalidPriority = errors.New("invalid priority")
	// ErrTooManyJobs: the device already has Quota.MaxActive open or queued jobs.
	ErrTooManyJobs = errors.New("too many active jobs")
	// ErrJobRate: the device created Quota.MaxPerHour jobs in the last hour.
	ErrJobRate = errors.New("too many jobs created")
	// ErrBadCode: no live pairing matches the code (wrong, expired, used or burned).
	ErrBadCode = errors.New("bad pairing code")
)

// Priority orders work: lower runs first.
type Priority int16

// Priorities.
const (
	PriorityNow     Priority = 0
	PrioritySoon    Priority = 1
	PriorityPrepare Priority = 2
)

// JobStatus is the life cycle of a job.
type JobStatus string

// Job statuses.
const (
	JobOpen      JobStatus = "open"      // chapters are still being submitted
	JobQueued    JobStatus = "queued"    // closed, waiting for or under synthesis
	JobDone      JobStatus = "done"      // every sentence synthesized
	JobCancelled JobStatus = "cancelled" // cancelled by the phone
)

// ChapterStatus is the life cycle of a chapter.
type ChapterStatus string

// Chapter statuses.
const (
	ChapterPending   ChapterStatus = "pending"
	ChapterSynth     ChapterStatus = "synth"
	ChapterReady     ChapterStatus = "ready"     // all audio ready, waiting to be pushed/acked
	ChapterDelivered ChapterStatus = "delivered" // acked by the phone; text purged
	ChapterFailed    ChapterStatus = "failed"    // no sentence succeeded; still pushed (errors only) and acked: DeliveredAt is set, the status stays
)

// Device is a paired phone.
type Device struct {
	ID         string
	Name       string
	TokenHash  []byte
	CreatedAt  time.Time
	LastSeenAt *time.Time
}

// Job is one book (or part) in one voice.
type Job struct {
	ID           string
	DeviceID     string // "" when not bound to a device
	BookID       string
	Model        string
	Voice        string
	Lang         string
	Priority     Priority
	Status       JobStatus
	ChapterCount int
	Total        int
	Done         int
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// NewJob holds what a phone submits in job.open.
type NewJob struct {
	ID           string
	DeviceID     string
	BookID       string
	Model        string
	Voice        string
	Lang         string
	Priority     Priority
	ChapterCount int
	// Quota is checked atomically with the insert, only when a job is
	// actually created for a device (a known id skips it).
	Quota Quota
}

// Quota bounds job creation per device. Zero fields mean no limit.
type Quota struct {
	MaxActive  int // open or queued jobs
	MaxPerHour int // jobs created in the last hour, whatever became of them
}

// Pairing is one pending (or used) pairing code. Only its hash is stored.
type Pairing struct {
	ID        string
	ExpiresAt time.Time
	Failures  int
	DeviceID  string // set once the code was redeemed
}

// PairRedeem is one attempt to exchange a pairing code for a device.
type PairRedeem struct {
	CodeHash    []byte
	Name        string // the new device's name
	TokenHash   []byte // the new device's token hash
	MaxFailures int    // wrong codes, in total, that burn the pairing
	Now         time.Time
}

// Chapter is the unit of delivery.
type Chapter struct {
	JobID         string
	Idx           int
	Status        ChapterStatus
	SentenceCount int
	Done          int
	Bytes         int64
	Boost         *Priority // overrides the job's priority for this chapter
	ReadyAt       *time.Time
	DeliveredAt   *time.Time
}

// SentenceInput is one sentence of job.chapter.
type SentenceInput struct {
	Idx  int
	Text string
}

// Sentence is a stored sentence. Text is "" and HasText false once purged.
type Sentence struct {
	Idx       int
	TextSHA1  [20]byte
	Text      string
	HasText   bool
	Status    string
	Attempts  int
	ErrorCode string
}

// SentenceAudio is one sentence of a settled chapter as the hub pushes it:
// its audio reference when done, its error code when failed.
type SentenceAudio struct {
	Idx        int
	TextSHA1   [20]byte
	Status     string
	ErrorCode  string
	CacheKey   [32]byte
	HasAudio   bool // done, with a cache key
	DurationMs int
}

// ChapterRef names a settled chapter (ready or failed) that the phone has
// not acked yet.
type ChapterRef struct {
	JobID         string
	Chapter       int
	Status        ChapterStatus
	SentenceCount int
}

// Claim is one sentence checked out of the queue for synthesis. Attempt
// fences it: completing, retrying, failing or releasing a claim whose
// attempt is no longer current (cancelled, recovered) changes nothing.
type Claim struct {
	JobID    string
	Chapter  int
	Idx      int
	Attempt  int
	Text     string
	HasText  bool
	TextSHA1 [20]byte
	Model    string
	Voice    string
	Lang     string
}

// String never shows the text, only its sha1 and length.
func (c Claim) String() string {
	return fmt.Sprintf("%s/%d/%d#%d text=sha1:%x/len:%d", c.JobID, c.Chapter, c.Idx, c.Attempt, c.TextSHA1, len(c.Text))
}

// LogValue keeps slog from printing the text.
func (c Claim) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Settled reports what finishing one sentence did to its chapter and job.
type Settled struct {
	Changed       bool          // false: the claim was stale, nothing was recorded
	ChapterDone   int           // sentences of the chapter synthesized so far
	ChapterTotal  int           // sentences in the chapter
	JobDone       int           // sentences of the job synthesized so far
	JobTotal      int           // sentences in the job
	ChapterStatus ChapterStatus // ready or failed once ChapterSettled
	// ChapterSettled is true exactly once per chapter: when its last
	// sentence finished. JobFinished likewise for the job (queued → done).
	ChapterSettled bool
	JobFinished    bool
}

// CacheEntry describes one content-addressed audio file.
type CacheEntry struct {
	Key        [32]byte
	Path       string // relative to the audio directory
	Bytes      int64
	SampleRate int
	DurationMs int
	Format     string // "pcm16" | "aac"
	LastUsedAt time.Time
}

// DeviceStore persists paired phones.
type DeviceStore interface {
	CreateDevice(ctx context.Context, name string, tokenHash []byte) (Device, error)
	DeviceByTokenHash(ctx context.Context, tokenHash []byte) (Device, error)
	TouchDevice(ctx context.Context, id string) error
	ListDevices(ctx context.Context) ([]Device, error)
	// DeleteDevice removes a device and its jobs. pgstore also notifies
	// db.DevicesChannel, so every server drops the device's connection.
	DeleteDevice(ctx context.Context, id string) error
	DeviceByID(ctx context.Context, id string) (Device, error)

	// CreatePairing stores a new code (by hash) and deletes every other
	// pairing, so at most one code is live.
	CreatePairing(ctx context.Context, codeHash []byte, expiresAt time.Time) (id string, err error)
	// RedeemPairing atomically checks the code against the live pairing.
	// A match creates the device and marks the pairing used. A miss counts a
	// failure (the pairing is burned at MaxFailures) and returns ErrBadCode,
	// as does the absence of a live pairing.
	RedeemPairing(ctx context.Context, r PairRedeem) (Device, error)
	GetPairing(ctx context.Context, id string) (Pairing, error)
	DeletePairing(ctx context.Context, id string) error
}

// JobStore persists jobs, chapters and sentences.
type JobStore interface {
	// CreateJob is idempotent: an existing id returns that job and created=false.
	// An existing id that belongs to another device returns ErrConflict.
	// A new job for a device is checked against j.Quota in the same
	// transaction: ErrTooManyJobs or ErrJobRate, and nothing is created.
	// Callers (the hub) must only pass job ids owned by the authenticated device
	// to the other methods: the store does not re-check ownership.
	CreateJob(ctx context.Context, j NewJob) (job Job, created bool, err error)
	GetJob(ctx context.Context, id string) (Job, error)
	// AddChapter stores the sentences of one chapter. A chapter that already
	// has sentences is never changed: resubmitting it is a no-op, whatever it
	// holds. Fails with ErrJobNotOpen after CloseJob and with
	// ErrInvalidText (nothing stored) for invalid UTF-8 or a NUL byte.
	AddChapter(ctx context.Context, jobID string, chapter int, sentences []SentenceInput) error
	// CloseJob moves an open job to queued, counts its sentences and wakes
	// the workers. Chapters without sentences are ready at once, and a job
	// without sentences is done at once.
	CloseJob(ctx context.Context, jobID string) (Job, error)
	// CancelJob cancels an open or queued job and purges all of its text.
	// It is a no-op for a done or already cancelled job.
	CancelJob(ctx context.Context, jobID string) error
	ListJobsByDevice(ctx context.Context, deviceID string) ([]Job, error)
	ListChapters(ctx context.Context, jobID string) ([]Chapter, error)
	ChapterSentences(ctx context.Context, jobID string, chapter int) ([]Sentence, error)
	// MarkChapterReady: pending|synth → ready. Returns false if not applicable.
	MarkChapterReady(ctx context.Context, jobID string, chapter int) (bool, error)
	// MarkChapterDelivered acks a settled chapter: ready → delivered, or a
	// failed chapter keeps its status; both get DeliveredAt and lose their
	// text. A duplicate ack, or an ack of an unsettled chapter, returns false
	// and no error.
	MarkChapterDelivered(ctx context.Context, jobID string, chapter int) (bool, error)
	// ChapterAudio lists the sentences of a chapter in idx order with their
	// audio references.
	ChapterAudio(ctx context.Context, jobID string, chapter int) ([]SentenceAudio, error)
	// UndeliveredChapters lists the device's settled, unacked chapters of
	// queued or done jobs, in the order they settled.
	UndeliveredChapters(ctx context.Context, deviceID string) ([]ChapterRef, error)
	// CountActiveJobs counts the device's open and queued jobs.
	CountActiveJobs(ctx context.Context, deviceID string) (int, error)
	// FinishJob marks a queued job done (all sentences synthesized). Chapters
	// may still wait for delivery. Returns false if the job was not queued.
	FinishJob(ctx context.Context, jobID string) (bool, error)
	// CompleteSentence records the audio of a pending or synth sentence and
	// counts it in its chapter and job. A repeat returns false.
	CompleteSentence(ctx context.Context, jobID string, chapter, idx int, cacheKey [32]byte, durationMs int) (bool, error)
}

// CacheStore indexes the audio files.
type CacheStore interface {
	// GetCache returns an entry and marks it used.
	GetCache(ctx context.Context, key [32]byte) (CacheEntry, error)
	PutCache(ctx context.Context, e CacheEntry) error
	CacheTotalBytes(ctx context.Context) (int64, error)
	// EvictionCandidates lists, oldest first, the entries to drop so the total
	// fits maxBytes. Audio referenced by an undelivered chapter is pinned:
	// never listed, but counted. Nothing is deleted here.
	EvictionCandidates(ctx context.Context, maxBytes int64) ([]CacheEntry, error)
	// DeleteCacheEntry removes an entry after its file is gone, unless it was
	// used again (lastUsedAt changed) or became pinned. Returns whether it went.
	DeleteCacheEntry(ctx context.Context, key [32]byte, lastUsedAt time.Time) (bool, error)
}

// QueueStore is the synthesis work queue over the sentences of queued jobs.
// One sentence is claimed at a time; nothing is held open while it is
// synthesized. A chapter settles (ready, or failed when none of its
// sentences succeeded) when its last sentence finishes, and the job is done
// when no sentence of it is left; both happen exactly once.
type QueueStore interface {
	// ClaimNext claims the best pending sentence of a queued job of model:
	// lowest effective priority (chapter boost, else job priority), oldest
	// job, then reading order. Sentences waiting for a retry are skipped.
	// ok is false when there is nothing to do.
	ClaimNext(ctx context.Context, model string) (c Claim, ok bool, err error)
	// CompleteClaim records the audio of a claimed sentence.
	CompleteClaim(ctx context.Context, c Claim, cacheKey [32]byte, durationMs int) (Settled, error)
	// RetryClaim puts a claimed sentence back, to be claimed again from notBefore.
	RetryClaim(ctx context.Context, c Claim, code string, notBefore time.Time) (bool, error)
	// FailClaim gives up on a claimed sentence and purges its text.
	FailClaim(ctx context.Context, c Claim, code string) (Settled, error)
	// ReleaseClaim puts a claimed sentence back untried (graceful shutdown):
	// the attempt is not counted.
	ReleaseClaim(ctx context.Context, c Claim) (bool, error)
	// RecoverClaims runs at start-up, before any worker: claims left by a
	// crash go back to pending, or fail (text purged) once they used
	// maxAttempts, so a sentence that crashes the process cannot loop.
	RecoverClaims(ctx context.Context, maxAttempts int) (requeued, failed int64, err error)
	// BoostChapter overrides the job's priority for one chapter.
	BoostChapter(ctx context.Context, jobID string, chapter int, p Priority) error
}

// MaintenanceStore runs the periodic clean-up.
type MaintenanceStore interface {
	// PurgeText removes any text left on acked chapters and cancelled jobs.
	PurgeText(ctx context.Context) (int64, error)
	// DeleteJobsBefore removes cancelled, abandoned-open and done jobs last
	// updated before t; a done job with an undelivered chapter is kept.
	DeleteJobsBefore(ctx context.Context, t time.Time) (int64, error)
	// ExpireIdle runs before DeleteJobsBefore with the same cut-off. A queued
	// job idle since before t can never run (its model is gone): it is
	// cancelled and its text purged. Ready chapters not acked since before t
	// lose their text (their audio stays for a late ack).
	ExpireIdle(ctx context.Context, t time.Time) (jobsCancelled, textPurged int64, err error)
}

// Store is everything the server persists.
type Store interface {
	DeviceStore
	JobStore
	QueueStore
	CacheStore
	MaintenanceStore
	Close()
}

// ValidText reports whether a sentence can be stored: valid UTF-8, no NUL.
func ValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// Valid reports whether p is one of the three priorities.
func (p Priority) Valid() bool { return p >= PriorityNow && p <= PriorityPrepare }

// TextSHA1 is the phone's cache key for a sentence (SHA-1 of the UTF-8 text).
func TextSHA1(text string) [20]byte {
	return sha1.Sum([]byte(text)) //nolint:gosec // see import
}
