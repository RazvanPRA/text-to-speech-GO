// Package store defines the persistence contract for the whole process:
// devices, jobs, chapters, sentences and the audio cache. pgstore implements
// it on Postgres; memstore is an in-memory fake with the same behaviour
// (both pass storetest.Run).
package store

import (
	"context"
	"crypto/sha1" //nolint:gosec // SHA-1 of the text is the phone's cache key, not a security primitive
	"errors"
	"time"
)

// Errors returned by every implementation.
var (
	ErrNotFound   = errors.New("not found")
	ErrJobNotOpen = errors.New("job is not open")
	ErrConflict   = errors.New("conflict")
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
	ChapterFailed    ChapterStatus = "failed"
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
}

// Chapter is the unit of delivery.
type Chapter struct {
	JobID         string
	Idx           int
	Status        ChapterStatus
	SentenceCount int
	Done          int
	Bytes         int64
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
	Idx      int
	TextSHA1 [20]byte
	Text     string
	HasText  bool
	Status   string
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
	DeleteDevice(ctx context.Context, id string) error
}

// JobStore persists jobs, chapters and sentences.
type JobStore interface {
	// CreateJob is idempotent: an existing id returns that job and created=false.
	CreateJob(ctx context.Context, j NewJob) (job Job, created bool, err error)
	GetJob(ctx context.Context, id string) (Job, error)
	// AddChapter stores the sentences of one chapter. Resubmitting the same
	// chapter is a no-op. Fails with ErrJobNotOpen after CloseJob.
	AddChapter(ctx context.Context, jobID string, chapter int, sentences []SentenceInput) error
	// CloseJob moves an open job to queued and counts its sentences.
	CloseJob(ctx context.Context, jobID string) (Job, error)
	// CancelJob cancels unfinished work and purges its text. Idempotent.
	CancelJob(ctx context.Context, jobID string) error
	ListJobsByDevice(ctx context.Context, deviceID string) ([]Job, error)
	ListChapters(ctx context.Context, jobID string) ([]Chapter, error)
	ChapterSentences(ctx context.Context, jobID string, chapter int) ([]Sentence, error)
	// MarkChapterReady: pending|synth → ready. Returns false if not applicable.
	MarkChapterReady(ctx context.Context, jobID string, chapter int) (bool, error)
	// MarkChapterDelivered: ready → delivered and purges the chapter's text.
	// A duplicate ack returns false and no error.
	MarkChapterDelivered(ctx context.Context, jobID string, chapter int) (bool, error)
}

// CacheStore indexes the audio files.
type CacheStore interface {
	// GetCache returns an entry and marks it used.
	GetCache(ctx context.Context, key [32]byte) (CacheEntry, error)
	PutCache(ctx context.Context, e CacheEntry) error
	CacheTotalBytes(ctx context.Context) (int64, error)
	// EvictCache drops least recently used entries until the total is at most
	// maxBytes and returns them, so the caller deletes the files.
	EvictCache(ctx context.Context, maxBytes int64) ([]CacheEntry, error)
}

// MaintenanceStore runs the periodic clean-up.
type MaintenanceStore interface {
	// PurgeText removes any text left on delivered chapters and cancelled jobs.
	PurgeText(ctx context.Context) (int64, error)
	// DeleteJobsBefore removes finished, cancelled or abandoned-open jobs
	// last updated before t.
	DeleteJobsBefore(ctx context.Context, t time.Time) (int64, error)
}

// Store is everything the server persists.
type Store interface {
	DeviceStore
	JobStore
	CacheStore
	MaintenanceStore
	Close()
}

// TextSHA1 is the phone's cache key for a sentence (SHA-1 of the UTF-8 text).
func TextSHA1(text string) [20]byte {
	return sha1.Sum([]byte(text)) //nolint:gosec // see import
}
