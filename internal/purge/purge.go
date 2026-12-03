// Package purge runs the periodic clean-up: leftover book text, old jobs and
// the audio cache size cap (LRU, files deleted from the audio volume).
package purge

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Store is what the purger needs.
type Store interface {
	store.MaintenanceStore
	store.CacheStore
}

// Purger cleans up on a schedule.
type Purger struct {
	Store         Store
	AudioDir      string
	MaxCacheBytes int64         // 0 disables eviction
	JobRetention  time.Duration // jobs idle longer than this are deleted (unless queued)
	Interval      time.Duration
	Log           *slog.Logger
	Now           func() time.Time
}

// Report says what one run did.
type Report struct {
	TextPurged   int64
	JobsDeleted  int64
	Evicted      int
	FilesRemoved int
	BytesFreed   int64
	Orphans      []string // rows deleted but files that could not be removed (for manual clean-up)
}

// RunOnce performs one clean-up pass. It keeps going after a failed step and
// returns the first error.
func (p *Purger) RunOnce(ctx context.Context) (Report, error) {
	var r Report
	var errs []error
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	n, err := p.Store.PurgeText(ctx)
	r.TextPurged = n
	errs = append(errs, err)

	if p.JobRetention > 0 {
		n, err = p.Store.DeleteJobsBefore(ctx, now().Add(-p.JobRetention))
		r.JobsDeleted = n
		errs = append(errs, err)
	}
	if p.MaxCacheBytes > 0 {
		errs = append(errs, p.evict(ctx, &r))
	}
	return r, errors.Join(errs...)
}

// evict is two-phase: the row goes first, only if the entry was not used again
// and is not pinned by an undelivered chapter (checked atomically in the
// store), then the file. A file that cannot be removed is reported as an
// orphan, never silently forgotten.
//
// TODO(S5): cache writes and this eviction must share an advisory lock, so a
// file re-created between the two phases is never removed.
func (p *Purger) evict(ctx context.Context, r *Report) error {
	cands, err := p.Store.EvictionCandidates(ctx, p.MaxCacheBytes)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range cands {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		ok, err := p.Store.DeleteCacheEntry(ctx, e.Key, e.LastUsedAt)
		if err != nil || !ok {
			errs = append(errs, err)
			continue
		}
		r.Evicted++
		r.BytesFreed += e.Bytes
		removed, err := p.removeFile(e.Path)
		if err != nil {
			r.Orphans = append(r.Orphans, e.Path)
			errs = append(errs, err)
			continue
		}
		if removed {
			r.FilesRemoved++
		}
	}
	return errors.Join(errs...)
}

// removeFile deletes a cache file. Paths come from the database but are
// still checked to stay inside AudioDir. A missing file is not an error.
func (p *Purger) removeFile(rel string) (bool, error) {
	if !filepath.IsLocal(rel) {
		return false, errors.New("refusing to remove a path outside the audio directory")
	}
	err := os.Remove(filepath.Join(p.AudioDir, rel))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

// Run calls RunOnce at start and then every Interval until ctx ends.
func (p *Purger) Run(ctx context.Context) {
	interval := p.Interval
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		r, err := p.RunOnce(ctx)
		if p.Log != nil {
			attrs := []any{"textPurged", r.TextPurged, "jobsDeleted", r.JobsDeleted,
				"evicted", r.Evicted, "filesRemoved", r.FilesRemoved, "bytesFreed", r.BytesFreed, "orphans", r.Orphans}
			if err != nil {
				p.Log.Error("purge", append(attrs, "err", err)...)
			} else {
				p.Log.Info("purge", attrs...)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
