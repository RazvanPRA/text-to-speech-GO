package server

import (
	"errors"
	"fmt"

	"github.com/coder/websocket"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Handlers reply with protocol errors that never contain sentence text;
// logs carry job ids, chapter and sentence numbers only.

const (
	maxIDBytes   = 255 // jobId must fit the frame's u8 length
	maxLangBytes = 35
)

// ownedJob loads a job of this device, or reports not_found.
func (c *conn) ownedJob(jobID string) (store.Job, bool) {
	if !validID(jobID) { // a NUL or oversized id would only make Postgres fail
		c.sendError(protocol.CodeNotFound, "unknown job", "")
		return store.Job{}, false
	}
	j, err := c.h.o.Store.GetJob(c.ctx, jobID)
	if err == nil && j.DeviceID == c.device.ID {
		c.h.noteJob(j.ID, c.device.ID)
		return j, true
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		c.internal("get job", jobID, err)
		return store.Job{}, false
	}
	c.sendError(protocol.CodeNotFound, "unknown job", jobID)
	return store.Job{}, false
}

func (c *conn) internal(what, jobID string, err error) {
	if c.ctx.Err() != nil {
		return
	}
	c.log.Error("ws "+what, "job", jobID, "err", err)
	c.sendError(protocol.CodeInternal, "server error, try again", jobID)
}

func validID(s string) bool { return s != "" && len(s) <= maxIDBytes && store.ValidText(s) }

func (c *conn) onJobOpen(m protocol.JobOpen) {
	lim := c.h.o.Limits
	if !protocol.ValidJobID(m.JobID) {
		c.sendError(protocol.CodeBadMessage, "jobId must be a UUID", "")
		return
	}
	prio, err := protocol.ParsePriority(m.Priority)
	if err != nil || !validID(m.BookID) || len(m.Lang) > maxLangBytes || !store.ValidText(m.Lang) ||
		m.ChapterCount < 1 || m.ChapterCount > lim.MaxJobSentences {
		c.sendError(protocol.CodeBadMessage, "bad bookId, lang, priority or chapterCount", m.JobID)
		return
	}
	// A known job: reconnect mid-upload, or a resend after close.
	if j, err := c.h.o.Store.GetJob(c.ctx, m.JobID); err == nil {
		if j.DeviceID != c.device.ID {
			c.sendError(protocol.CodeNotFound, "unknown job", m.JobID)
			return
		}
		c.h.noteJob(j.ID, c.device.ID)
		c.answerKnownJob(j)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		c.internal("get job", m.JobID, err)
		return
	}
	model, voice, err := c.h.o.Models.Resolve(m.Model, m.Voice)
	switch {
	case errors.Is(err, engine.ErrUnknownVoice):
		c.sendError(protocol.CodeUnknownVoice, "the model has no such voice", m.JobID)
		return
	case err != nil:
		c.sendError(protocol.CodeUnknownModel, "the model is not loaded on this server", m.JobID)
		return
	}
	// The quota is checked inside the insert transaction, so two
	// connections of one device (a replace) cannot both pass it.
	j, created, err := c.h.o.Store.CreateJob(c.ctx, store.NewJob{
		ID: m.JobID, DeviceID: c.device.ID, BookID: m.BookID, Model: model.ID, Voice: voice,
		Lang: m.Lang, Priority: prio, ChapterCount: m.ChapterCount,
		Quota: store.Quota{MaxActive: lim.MaxActiveJobs, MaxPerHour: lim.MaxJobsPerHour},
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		c.sendError(protocol.CodeNotFound, "unknown job", m.JobID)
		return
	case errors.Is(err, store.ErrTooManyJobs):
		c.sendError(protocol.CodeTooManyJobs, fmt.Sprintf("at most %d open or queued jobs", lim.MaxActiveJobs), m.JobID)
		return
	case errors.Is(err, store.ErrJobRate):
		c.log.Warn("job rate limited", "job", m.JobID)
		c.sendError(protocol.CodeRateLimited, fmt.Sprintf("at most %d new jobs per hour", lim.MaxJobsPerHour), m.JobID)
		return
	}
	if err != nil {
		c.internal("create job", m.JobID, err)
		return
	}
	c.h.noteJob(j.ID, c.device.ID)
	if !created { // lost a race with ourselves
		c.answerKnownJob(j)
		return
	}
	c.log.Info("job opened", "job", j.ID, "model", j.Model, "voice", j.Voice, "chapters", j.ChapterCount)
}

// answerKnownJob replies to job.open/job.close of a job that exists.
func (c *conn) answerKnownJob(j store.Job) {
	switch j.Status {
	case store.JobOpen:
		// upload continues; nothing to say
	case store.JobCancelled:
		c.sendError(protocol.CodeNotFound, "the job was cancelled", j.ID)
	default:
		if err := c.send(protocol.JobAccepted{JobID: j.ID, Total: j.Total}); err != nil {
			c.shutdown(websocket.StatusInternalError, "write failed")
		}
	}
}

// rejectJob cancels a job whose upload broke the rules; its text goes with it.
func (c *conn) rejectJob(jobID, reason string) {
	if err := c.h.o.Store.CancelJob(c.ctx, jobID); err != nil {
		c.internal("cancel job", jobID, err)
		return
	}
	c.h.forgetJob(jobID)
	c.log.Warn("job rejected", "job", jobID, "reason", reason)
	c.sendError(protocol.CodeInvalidJob, reason, jobID)
}

func (c *conn) onJobChapter(m protocol.JobChapter) {
	j, ok := c.ownedJob(m.JobID)
	if !ok {
		return
	}
	if j.Status != store.JobOpen {
		return // already closed or cancelled: a resend after reconnect
	}
	lim := c.h.o.Limits
	if m.Chapter < 0 || m.Chapter >= j.ChapterCount {
		c.rejectJob(j.ID, fmt.Sprintf("chapter %d is outside 0..%d", m.Chapter, j.ChapterCount-1))
		return
	}
	if err := protocol.ValidateChapter(m.Sentences, lim.MaxSentenceChars); err != nil {
		c.rejectJob(j.ID, fmt.Sprintf("chapter %d: %v", m.Chapter, err))
		return
	}
	// The limit counts what is stored, so neither a reconnect nor a resend
	// resets it; the store never grows a chapter that already has sentences.
	chs, err := c.h.o.Store.ListChapters(c.ctx, j.ID)
	if err != nil {
		c.internal("list chapters", j.ID, err)
		return
	}
	stored := 0
	for _, ch := range chs {
		if ch.Idx == m.Chapter && ch.SentenceCount > 0 {
			return // a resend
		}
		stored += ch.SentenceCount
	}
	if stored+len(m.Sentences) > lim.MaxJobSentences {
		c.rejectJob(j.ID, fmt.Sprintf("more than %d sentences", lim.MaxJobSentences))
		return
	}
	in := make([]store.SentenceInput, len(m.Sentences))
	for i, s := range m.Sentences {
		in[i] = store.SentenceInput{Idx: s.Idx, Text: s.Text}
	}
	switch err := c.h.o.Store.AddChapter(c.ctx, j.ID, m.Chapter, in); {
	case err == nil, errors.Is(err, store.ErrJobNotOpen):
	case errors.Is(err, store.ErrInvalidText):
		c.rejectJob(j.ID, fmt.Sprintf("chapter %d: invalid text", m.Chapter))
	default:
		c.internal("add chapter", j.ID, err)
	}
}

func (c *conn) onJobClose(m protocol.JobClose) {
	j, ok := c.ownedJob(m.JobID)
	if !ok {
		return
	}
	if j.Status != store.JobOpen {
		c.answerKnownJob(j)
		return
	}
	j, err := c.h.o.Store.CloseJob(c.ctx, j.ID)
	if err != nil && !errors.Is(err, store.ErrJobNotOpen) {
		c.internal("close job", m.JobID, err)
		return
	}
	if j.Total > c.h.o.Limits.MaxJobSentences { // a second safety net: the count is exact here
		c.rejectJob(j.ID, fmt.Sprintf("more than %d sentences", c.h.o.Limits.MaxJobSentences))
		return
	}
	c.log.Info("job queued", "job", j.ID, "sentences", j.Total)
	c.answerKnownJob(j)
	if j.Status == store.JobDone { // nothing to synthesize: no scheduler event will come
		c.markJobDone(j.ID)
	}
	c.wake() // empty chapters are ready at once
}

func (c *conn) onChapterAck(m protocol.ChapterAck) {
	j, ok := c.ownedJob(m.JobID)
	if !ok {
		return
	}
	if m.Chapter < 0 || m.Chapter >= j.ChapterCount {
		c.sendError(protocol.CodeNotFound, "unknown chapter", m.JobID)
		return
	}
	ok, err := c.h.o.Store.MarkChapterDelivered(c.ctx, m.JobID, m.Chapter)
	if err != nil {
		c.internal("ack chapter", m.JobID, err)
		return
	}
	c.mu.Lock()
	delete(c.inFlight, chapterRef{m.JobID, m.Chapter})
	c.mu.Unlock()
	if ok {
		c.log.Debug("chapter delivered", "job", m.JobID, "chapter", m.Chapter)
	}
	c.wake()
}

func (c *conn) onJobCancel(m protocol.JobCancel) {
	if _, ok := c.ownedJob(m.JobID); !ok {
		return
	}
	if err := c.h.o.Store.CancelJob(c.ctx, m.JobID); err != nil {
		c.internal("cancel job", m.JobID, err)
		return
	}
	c.h.forgetJob(m.JobID)
	c.mu.Lock()
	for r := range c.inFlight {
		if r.job == m.JobID {
			delete(c.inFlight, r)
		}
	}
	delete(c.progress, m.JobID)
	c.mu.Unlock()
	c.log.Info("job cancelled", "job", m.JobID)
	c.wake()
}

func (c *conn) onJobPriority(m protocol.JobPriority) {
	j, ok := c.ownedJob(m.JobID)
	if !ok {
		return
	}
	if m.Chapter < 0 || m.Chapter >= j.ChapterCount {
		c.sendError(protocol.CodeNotFound, "unknown chapter", m.JobID)
		return
	}
	p, err := protocol.ParsePriority(m.Priority)
	if err != nil || m.Priority == "" {
		c.sendError(protocol.CodeBadMessage, "priority must be now, soon or prepare", m.JobID)
		return
	}
	switch err := c.h.o.Store.BoostChapter(c.ctx, m.JobID, m.Chapter, p); {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		c.sendError(protocol.CodeNotFound, "unknown chapter", m.JobID)
	default:
		c.internal("boost chapter", m.JobID, err)
	}
}

// ---- push ----

// pushReady pushes settled, unacked chapters until chaptersInFlight are
// waiting for an ack.
func (c *conn) pushReady() error {
	refs, err := c.h.o.Store.UndeliveredChapters(c.ctx, c.device.ID)
	if err != nil {
		return err
	}
	// Forget in-flight chapters that are no longer waiting (acked, cancelled
	// or purged), so they cannot hold the window shut.
	live := make(map[chapterRef]bool, len(refs))
	for _, r := range refs {
		live[chapterRef{r.JobID, r.Chapter}] = true
	}
	c.mu.Lock()
	for k := range c.inFlight {
		if !live[k] {
			delete(c.inFlight, k)
		}
	}
	c.mu.Unlock()
	for _, r := range refs {
		key := chapterRef{r.JobID, r.Chapter}
		c.mu.Lock()
		if c.inFlight[key] {
			c.mu.Unlock()
			continue
		}
		if len(c.inFlight) >= c.h.o.Limits.ChaptersInFlight {
			c.mu.Unlock()
			return nil
		}
		c.inFlight[key] = true
		c.mu.Unlock()
		c.h.noteJob(r.JobID, c.device.ID)
		if err := c.pushChapter(r); err != nil {
			return err
		}
	}
	return nil
}

func (c *conn) pushChapter(r store.ChapterRef) error {
	items, err := c.h.o.Store.ChapterAudio(c.ctx, r.JobID, r.Chapter)
	if err != nil {
		return err
	}
	if err := c.send(protocol.ChapterBegin{JobID: r.JobID, Chapter: r.Chapter, Sentences: len(items)}); err != nil {
		return err
	}
	frames, failed := 0, 0
	for _, it := range items {
		ok, err := c.pushSentence(r, it)
		if err != nil {
			return err
		}
		if ok {
			frames++
		} else {
			failed++
		}
	}
	status := protocol.ChapterReady
	if r.Status == store.ChapterFailed {
		status = protocol.ChapterFailed
	}
	c.log.Debug("chapter pushed", "job", r.JobID, "chapter", r.Chapter, "frames", frames, "failed", failed)
	return c.send(protocol.ChapterEnd{JobID: r.JobID, Chapter: r.Chapter, Status: status, Frames: frames, Failed: failed})
}

// pushSentence sends one frame, or a sentence.error when there is no audio
// to send. It reports whether a frame went out.
func (c *conn) pushSentence(r store.ChapterRef, it store.SentenceAudio) (bool, error) {
	code := it.ErrorCode
	if it.HasAudio {
		enc, ok, err := c.h.o.Audio.Get(c.ctx, it.CacheKey)
		if err != nil {
			if c.ctx.Err() != nil {
				return false, c.ctx.Err()
			}
			c.log.Error("ws read audio", "job", r.JobID, "chapter", r.Chapter, "idx", it.Idx, "err", err)
		}
		if err == nil && ok && enc.Format == c.h.o.Format {
			b, err := protocol.EncodeFrame(protocol.Frame{
				JobID: r.JobID, Chapter: uint32(r.Chapter), Idx: uint32(it.Idx), //nolint:gosec // non-negative, bounded by limits
				TextSHA1: it.TextSHA1, DurationMs: uint32(enc.DurationMs), Rate: uint32(enc.SampleRate), //nolint:gosec // positive
				Format: enc.Format.Code(), Data: enc.Data,
			})
			if err != nil {
				return false, err
			}
			return true, c.write(websocket.MessageBinary, b)
		}
		code = protocol.CodeAudioMissing
	}
	if code == "" {
		code = protocol.CodeAudioMissing
	}
	return false, c.send(protocol.SentenceError{JobID: r.JobID, Chapter: r.Chapter, Idx: it.Idx, Code: code})
}
