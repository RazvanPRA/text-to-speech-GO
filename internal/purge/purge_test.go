package purge

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
)

var ctx = context.Background()

func put(t *testing.T, s store.Store, dir string, b byte, size int64, onDisk bool) string {
	t.Helper()
	var k [32]byte
	k[0] = b
	rel := filepath.Join("ab", string(rune('a'+b))+".m4a")
	if onDisk {
		if err := os.MkdirAll(filepath.Join(dir, "ab"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutCache(ctx, store.CacheEntry{Key: k, Path: rel, Bytes: size, SampleRate: 24000, DurationMs: 1, Format: "aac"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	return filepath.Join(dir, rel)
}

func TestEvictsOldestAndRemovesFiles(t *testing.T) {
	dir := t.TempDir()
	s := memstore.New(nil)
	oldest := put(t, s, dir, 1, 100, true)
	missing := put(t, s, dir, 2, 100, false) // indexed but already gone from disk
	newest := put(t, s, dir, 3, 100, true)
	_ = missing

	p := &Purger{Store: s, AudioDir: dir, MaxCacheBytes: 150}
	r, err := p.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.Evicted != 2 || r.FilesRemoved != 1 || r.BytesFreed != 200 {
		t.Fatalf("report %+v", r)
	}
	if _, err := os.Stat(oldest); !os.IsNotExist(err) {
		t.Fatal("oldest file kept")
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatal("newest file removed")
	}
}

func TestRefusesPathsOutsideAudioDir(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "keep.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := memstore.New(nil)
	var k [32]byte
	_ = s.PutCache(ctx, store.CacheEntry{Key: k, Path: "../../" + filepath.Base(outside), Bytes: 10, Format: "aac"})
	p := &Purger{Store: s, AudioDir: dir, MaxCacheBytes: 1}
	r, err := p.RunOnce(ctx)
	if err == nil {
		t.Fatal("expected an error for a path outside the audio dir")
	}
	if len(r.Orphans) != 1 {
		t.Fatalf("orphan not reported: %+v", r)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("file outside the audio dir was removed")
	}
}

func TestPurgesTextAndOldJobs(t *testing.T) {
	s := memstore.New(nil)
	_, _, _ = s.CreateJob(ctx, store.NewJob{ID: "abandoned", BookID: "b", Model: "m", Voice: "v", Lang: "en-US"})
	_, _, _ = s.CreateJob(ctx, store.NewJob{ID: "c", BookID: "b", Model: "m", Voice: "v", Lang: "en-US"})
	_ = s.AddChapter(ctx, "c", 0, []store.SentenceInput{{Idx: 0, Text: "secret"}})
	_ = s.CancelJob(ctx, "c")

	p := &Purger{Store: s, JobRetention: time.Hour, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }}
	r, err := p.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.JobsDeleted != 2 {
		t.Fatalf("report %+v", r)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		(&Purger{Store: memstore.New(nil), Interval: time.Hour}).Run(c)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestSweepsStaleTempFilesOnly(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	mk := func(rel string, dirEntry bool, mod time.Time) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if dirEntry {
			if err := os.MkdirAll(filepath.Join(p, "x"), 0o750); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	staleFile := mk("ab/.tmp-123", false, old)
	staleDir := mk(".tmp-aac-9", true, old)
	fresh := mk("ab/.tmp-456", false, time.Now())
	real := mk("ab/abcd.m4a", false, old)
	p := &Purger{Store: memstore.New(time.Now), AudioDir: dir}
	r, err := p.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.TempRemoved != 2 {
		t.Fatalf("removed %d", r.TempRemoved)
	}
	for _, gone := range []string{staleFile, staleDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s kept", gone)
		}
	}
	for _, kept := range []string{fresh, real} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s removed", kept)
		}
	}
}
