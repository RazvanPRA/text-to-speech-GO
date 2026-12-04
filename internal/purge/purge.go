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
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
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
	Locks         *keylock.Locks // shared with audiostore.Store (nil: no other writer)
}

// Report says what one run did.
type Report struct {
	TextPurged   int64
	JobsDeleted  int64
	JobsExpired  int64 // queued jobs that could never run, cancelled
	Evicted      int
	FilesRemoved int
	BytesFreed   int64
	Orphans      []string // rows deleted but files that could not be removed (for manual clean-up)
	TempRemoved  int      // stale .tmp-* files and folders left by a crash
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
		jobs, text, err := p.Store.ExpireIdle(ctx, now().Add(-p.JobRetention))
		r.JobsExpired, r.TextPurged = jobs, r.TextPurged+text
		errs = append(errs, err)
		n, err = p.Store.DeleteJobsBefore(ctx, now().Add(-p.JobRetention))
		r.JobsDeleted = n
		errs = append(errs, err)
	}
	if p.MaxCacheBytes > 0 {
		errs = append(errs, p.evict(ctx, &r))
	}
	if p.AudioDir != "" {
		n, err := sweepTemp(p.AudioDir, now().Add(-staleTemp))
		r.TempRemoved = n
		errs = append(errs, err)
	}
	return r, errors.Join(errs...)
}

// evict is two-phase: the row goes first, only if the entry was not used again
// and is not pinned by an undelivered chapter (checked atomically in the
// store), then the file. Both happen under the key's lock, which
// audiostore.Put also takes, so a file re-written in between is never removed.
// A file that cannot be removed is reported as an orphan.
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
		unlock := p.Locks.Lock(e.Key)
		ok, err := p.Store.DeleteCacheEntry(ctx, e.Key, e.LastUsedAt)
		if err != nil || !ok {
			unlock()
			errs = append(errs, err)
			continue
		}
		r.Evicted++
		r.BytesFreed += e.Bytes
		removed, err := p.removeFile(e.Path)
		unlock()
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
			attrs := []any{"textPurged", r.TextPurged, "jobsDeleted", r.JobsDeleted, "jobsExpired", r.JobsExpired,
				"evicted", r.Evicted, "filesRemoved", r.FilesRemoved, "bytesFreed", r.BytesFreed, "orphans", r.Orphans, "tempRemoved", r.TempRemoved}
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

// staleTemp is how old a temporary file must be before the sweep removes it;
// a live write or encode never takes that long.
const staleTemp = time.Hour

// sweepTemp removes ".tmp-*" files and folders (audiostore writes and AAC
// encodes interrupted by a crash) older than before. They are not in
// audio_cache, so the size cap cannot see them.
func sweepTemp(dir string, before time.Time) (int, error) {
	root, err := os.OpenRoot(dir) // deletions cannot follow a symlink out of dir
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	n := 0
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if p == dir || !strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(before) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if err := root.RemoveAll(rel); err != nil {
			return err
		}
		n++
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return n, err
}
