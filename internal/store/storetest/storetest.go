// Package storetest is the behavioural contract of store.Store. Every
// implementation (memstore, pgstore) must pass Run.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// Factory returns a fresh, empty store for one subtest.
type Factory func(t *testing.T) store.Store

// Run executes the whole contract.
func Run(t *testing.T, newStore Factory) {
	cases := []struct {
		name string
		f    func(*testing.T, store.Store)
	}{
		{"Devices", testDevices},
		{"CreateJobIdempotent", testCreateJobIdempotent},
		{"JobUnknownDevice", testJobUnknownDevice},
		{"AddChapterAndClose", testAddChapterAndClose},
		{"ChapterLifecycleAndTextPurge", testChapterLifecycle},
		{"CancelPurgesText", testCancel},
		{"DeleteDeviceCascades", testDeleteDeviceCascades},
		{"Cache", testCache},
		{"EvictCacheLRU", testEvict},
		{"Maintenance", testMaintenance},
		{"ConcurrentAddChapter", testConcurrentAddChapter},
		{"CreateJobOtherDeviceConflicts", testCreateJobOtherDevice},
		{"UnboundJobsListing", testUnboundJobs},
		{"InvalidTextRejected", testInvalidText},
		{"CompleteSentenceCounts", testCompleteSentence},
		{"EvictionSkipsUndeliveredAudio", testEvictPinned},
		{"DeleteCacheEntryStale", testDeleteStale},
		{"DoneJobWithUndeliveredChapterKept", testDoneJobKept},
		{"CancelDoneJobIsNoop", testCancelDone},
		{"ActivityBumpsUpdatedAt", testActivityBumps},
	}
	cases = append(cases, queueCases...)
	cases = append(cases, deliveryCases...)
	cases = append(cases, securityCases...)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newStore(t)
			t.Cleanup(s.Close)
			c.f(t, s)
		})
	}
}

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newJob(id, device string) store.NewJob {
	return store.NewJob{ID: id, DeviceID: device, BookID: "book-1", Model: "kokoro", Voice: "af_heart",
		Lang: "en-US", Priority: store.PriorityPrepare, ChapterCount: 2}
}

func sentences(texts ...string) []store.SentenceInput {
	out := make([]store.SentenceInput, len(texts))
	for i, s := range texts {
		out[i] = store.SentenceInput{Idx: i, Text: s}
	}
	return out
}

func testDevices(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "Pixel 8 Pro", []byte("hash-1"))
	must(t, err)
	if d.ID == "" || d.Name != "Pixel 8 Pro" || d.LastSeenAt != nil {
		t.Fatalf("device %+v", d)
	}
	if _, err := s.CreateDevice(ctx, "dup", []byte("hash-1")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate token: %v", err)
	}
	got, err := s.DeviceByTokenHash(ctx, []byte("hash-1"))
	must(t, err)
	if got.ID != d.ID {
		t.Fatalf("by hash: %+v", got)
	}
	if _, err := s.DeviceByTokenHash(ctx, []byte("nope")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown hash: %v", err)
	}
	must(t, s.TouchDevice(ctx, d.ID))
	got, _ = s.DeviceByTokenHash(ctx, []byte("hash-1"))
	if got.LastSeenAt == nil {
		t.Fatal("touch did not set last_seen")
	}
	list, err := s.ListDevices(ctx)
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("list %d", len(list))
	}
	must(t, s.DeleteDevice(ctx, d.ID))
	if err := s.DeleteDevice(ctx, d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if err := s.TouchDevice(ctx, d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("touch deleted: %v", err)
	}
}

func testCreateJobIdempotent(t *testing.T, s store.Store) {
	j, created, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	if !created || j.Status != store.JobOpen || j.Priority != store.PriorityPrepare || j.ChapterCount != 2 {
		t.Fatalf("job %+v created=%v", j, created)
	}
	again, created, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	if created || again.ID != "job-1" || !again.CreatedAt.Equal(j.CreatedAt) {
		t.Fatalf("resubmit %+v created=%v", again, created)
	}
	if _, err := s.GetJob(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func testJobUnknownDevice(t *testing.T, s store.Store) {
	if _, _, err := s.CreateJob(ctx, newJob("job-x", "no-such-device")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func testAddChapterAndClose(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("One.", "Two.", "Three.")))
	must(t, s.AddChapter(ctx, "job-1", 1, sentences("Four.")))
	// Resubmitting a chapter (reconnect) adds nothing.
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("One.", "Two.", "Three.")))

	chs, err := s.ListChapters(ctx, "job-1")
	must(t, err)
	if len(chs) != 2 || chs[0].SentenceCount != 3 || chs[1].SentenceCount != 1 || chs[0].Status != store.ChapterPending {
		t.Fatalf("chapters %+v", chs)
	}
	ss, err := s.ChapterSentences(ctx, "job-1", 0)
	must(t, err)
	if len(ss) != 3 || ss[1].Text != "Two." || !ss[1].HasText || ss[1].TextSHA1 != store.TextSHA1("Two.") || ss[1].Status != "pending" {
		t.Fatalf("sentences %+v", ss)
	}

	j, err := s.CloseJob(ctx, "job-1")
	must(t, err)
	if j.Status != store.JobQueued || j.Total != 4 {
		t.Fatalf("closed %+v", j)
	}
	if err := s.AddChapter(ctx, "job-1", 2, sentences("Late.")); !errors.Is(err, store.ErrJobNotOpen) {
		t.Fatalf("add after close: %v", err)
	}
	if _, err := s.CloseJob(ctx, "job-1"); !errors.Is(err, store.ErrJobNotOpen) {
		t.Fatalf("double close: %v", err)
	}
	if err := s.AddChapter(ctx, "missing", 0, sentences("x")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("add to missing: %v", err)
	}
}

func testChapterLifecycle(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("Secret one.", "Secret two.")))
	_, err = s.CloseJob(ctx, "job-1")
	must(t, err)

	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 0); err != nil || ok {
		t.Fatalf("deliver before ready: %v %v", ok, err)
	}
	if ok, err := s.MarkChapterReady(ctx, "job-1", 0); err != nil || !ok {
		t.Fatalf("ready: %v %v", ok, err)
	}
	if ok, _ := s.MarkChapterReady(ctx, "job-1", 0); ok {
		t.Fatal("ready twice")
	}
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 0); err != nil || !ok {
		t.Fatalf("deliver: %v %v", ok, err)
	}
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 0); err != nil || ok {
		t.Fatalf("duplicate ack: %v %v", ok, err)
	}
	chs, _ := s.ListChapters(ctx, "job-1")
	if chs[0].Status != store.ChapterDelivered || chs[0].DeliveredAt == nil || chs[0].ReadyAt == nil {
		t.Fatalf("chapter %+v", chs[0])
	}
	ss, _ := s.ChapterSentences(ctx, "job-1", 0)
	for _, se := range ss {
		if se.HasText || se.Text != "" {
			t.Fatalf("text not purged: idx %d", se.Idx)
		}
		if se.TextSHA1 == ([20]byte{}) {
			t.Fatal("hash must survive the purge")
		}
	}
}

func testCancel(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("a.", "b.")))
	_, err = s.CloseJob(ctx, "job-1")
	must(t, err)
	must(t, s.CancelJob(ctx, "job-1"))
	must(t, s.CancelJob(ctx, "job-1")) // idempotent
	j, _ := s.GetJob(ctx, "job-1")
	if j.Status != store.JobCancelled {
		t.Fatalf("status %s", j.Status)
	}
	ss, _ := s.ChapterSentences(ctx, "job-1", 0)
	for _, se := range ss {
		if se.HasText || se.Status != "cancelled" {
			t.Fatalf("sentence %+v", se)
		}
	}
	if err := s.CancelJob(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cancel missing: %v", err)
	}
}

func testDeleteDeviceCascades(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "phone", []byte("h"))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("job-1", d.ID))
	must(t, err)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("x.")))
	jobs, err := s.ListJobsByDevice(ctx, d.ID)
	must(t, err)
	if len(jobs) != 1 || jobs[0].DeviceID != d.ID {
		t.Fatalf("jobs %+v", jobs)
	}
	must(t, s.DeleteDevice(ctx, d.ID))
	if _, err := s.GetJob(ctx, "job-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("job survived device delete: %v", err)
	}
}

func key(b byte) [32]byte {
	var k [32]byte
	k[0] = b
	return k
}

func entry(b byte, size int64) store.CacheEntry {
	return store.CacheEntry{Key: key(b), Path: fmt.Sprintf("%02x/%02x.m4a", b, b), Bytes: size,
		SampleRate: 24000, DurationMs: 1000, Format: "aac"}
}

func testCache(t *testing.T, s store.Store) {
	if _, err := s.GetCache(ctx, key(1)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty: %v", err)
	}
	must(t, s.PutCache(ctx, entry(1, 100)))
	must(t, s.PutCache(ctx, entry(2, 50)))
	e := entry(1, 120) // upsert replaces
	must(t, s.PutCache(ctx, e))
	got, err := s.GetCache(ctx, key(1))
	must(t, err)
	if got.Bytes != 120 || got.Path != "01/01.m4a" || got.Format != "aac" || got.SampleRate != 24000 {
		t.Fatalf("entry %+v", got)
	}
	total, err := s.CacheTotalBytes(ctx)
	must(t, err)
	if total != 170 {
		t.Fatalf("total %d", total)
	}
}

func testEvict(t *testing.T, s store.Store) {
	for b := byte(1); b <= 4; b++ {
		must(t, s.PutCache(ctx, entry(b, 100)))
		time.Sleep(2 * time.Millisecond)
	}
	// Using 1 makes it the most recent: LRU order is now 2, 3, 4, 1.
	_, err := s.GetCache(ctx, key(1))
	must(t, err)
	gone, err := evict(s, 250)
	must(t, err)
	if len(gone) != 2 {
		t.Fatalf("evicted %d", len(gone))
	}
	evicted := map[byte]bool{gone[0].Key[0]: true, gone[1].Key[0]: true}
	if !evicted[2] || !evicted[3] {
		t.Fatalf("wrong entries evicted: %v", evicted)
	}
	total, _ := s.CacheTotalBytes(ctx)
	if total != 200 {
		t.Fatalf("total after evict %d", total)
	}
	if gone, _ := evict(s, 1000); len(gone) != 0 {
		t.Fatalf("evicted under the cap: %d", len(gone))
	}
}

func testMaintenance(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("open-job", ""))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("queued-job", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "queued-job", 0, sentences("x.")))
	_, err = s.CloseJob(ctx, "queued-job")
	must(t, err)

	if _, err := s.PurgeText(ctx); err != nil {
		t.Fatal(err)
	}
	ss, _ := s.ChapterSentences(ctx, "queued-job", 0)
	if !ss[0].HasText {
		t.Fatal("purge removed text of undelivered work")
	}
	if n, err := s.DeleteJobsBefore(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("deleted recent jobs: %d %v", n, err)
	}
	// Abandoned open jobs go; queued work is never deleted by age.
	n, err := s.DeleteJobsBefore(ctx, time.Now().Add(time.Hour))
	must(t, err)
	if n != 1 {
		t.Fatalf("deleted %d", n)
	}
	if _, err := s.GetJob(ctx, "open-job"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("open job survived")
	}
	if _, err := s.GetJob(ctx, "queued-job"); err != nil {
		t.Fatalf("queued job deleted: %v", err)
	}
}

func testConcurrentAddChapter(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Add(2)
		go func() { defer wg.Done(); errs <- s.AddChapter(ctx, "job-1", i, sentences("a.", "b.")) }()
		go func() { defer wg.Done(); errs <- s.AddChapter(ctx, "job-1", i, sentences("a.", "b.")) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
	j, err := s.CloseJob(ctx, "job-1")
	must(t, err)
	if j.Total != 16 {
		t.Fatalf("total %d (duplicates or losses)", j.Total)
	}
}

// evict runs both eviction phases and returns what was deleted.
func evict(s store.Store, maxBytes int64) ([]store.CacheEntry, error) {
	cands, err := s.EvictionCandidates(ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	out := []store.CacheEntry{}
	for _, e := range cands {
		ok, err := s.DeleteCacheEntry(ctx, e.Key, e.LastUsedAt)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	return out, nil
}

func queuedJob(t *testing.T, s store.Store, id string, texts ...string) {
	t.Helper()
	_, _, err := s.CreateJob(ctx, newJob(id, ""))
	must(t, err)
	must(t, s.AddChapter(ctx, id, 0, sentences(texts...)))
	_, err = s.CloseJob(ctx, id)
	must(t, err)
}

func testCreateJobOtherDevice(t *testing.T, s store.Store) {
	a, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	b, err := s.CreateDevice(ctx, "b", []byte("hb"))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("job-1", a.ID))
	must(t, err)
	if _, _, err := s.CreateJob(ctx, newJob("job-1", b.ID)); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("other device: %v", err)
	}
	if _, _, err := s.CreateJob(ctx, newJob("job-1", "")); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("unbound reuse: %v", err)
	}
	if _, created, err := s.CreateJob(ctx, newJob("job-1", a.ID)); err != nil || created {
		t.Fatalf("same device: %v %v", created, err)
	}
}

func testUnboundJobs(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("bound", d.ID))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("unbound", ""))
	must(t, err)
	jobs, err := s.ListJobsByDevice(ctx, "")
	must(t, err)
	if len(jobs) != 1 || jobs[0].ID != "unbound" {
		t.Fatalf("unbound listing %+v", jobs)
	}
}

func testInvalidText(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	for _, bad := range []string{"nul\x00byte", "bad\xffutf8"} {
		err := s.AddChapter(ctx, "job-1", 0, sentences("fine.", bad))
		if !errors.Is(err, store.ErrInvalidText) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if chs, _ := s.ListChapters(ctx, "job-1"); len(chs) != 0 {
		t.Fatalf("partial chapter stored: %+v", chs)
	}
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("Ăștia sunt diacritice — ok.")))
}

func testCompleteSentence(t *testing.T, s store.Store) {
	queuedJob(t, s, "job-1", "a.", "b.")
	ok, err := s.CompleteSentence(ctx, "job-1", 0, 0, key(9), 1200)
	must(t, err)
	if !ok {
		t.Fatal("first completion")
	}
	if ok, _ := s.CompleteSentence(ctx, "job-1", 0, 0, key(9), 1200); ok {
		t.Fatal("repeat completion counted")
	}
	if ok, _ := s.CompleteSentence(ctx, "job-1", 0, 7, key(9), 1); ok {
		t.Fatal("unknown sentence completed")
	}
	chs, _ := s.ListChapters(ctx, "job-1")
	j, _ := s.GetJob(ctx, "job-1")
	if chs[0].Done != 1 || chs[0].Status != store.ChapterSynth || j.Done != 1 {
		t.Fatalf("chapter %+v job done %d", chs[0], j.Done)
	}
	ss, _ := s.ChapterSentences(ctx, "job-1", 0)
	if ss[0].Status != "done" || ss[1].Status != "pending" {
		t.Fatalf("statuses %s %s", ss[0].Status, ss[1].Status)
	}
}

func testEvictPinned(t *testing.T, s store.Store) {
	must(t, s.PutCache(ctx, entry(1, 100))) // used by the job below
	time.Sleep(2 * time.Millisecond)
	must(t, s.PutCache(ctx, entry(2, 100)))
	time.Sleep(2 * time.Millisecond)
	must(t, s.PutCache(ctx, entry(3, 100)))
	queuedJob(t, s, "job-1", "a.")
	_, err := s.CompleteSentence(ctx, "job-1", 0, 0, key(1), 10)
	must(t, err)

	// Cap 150: entry 1 is the oldest but pinned (chapter not delivered).
	// Its 100 bytes still count, so 2 and 3 must both go.
	gone, err := evict(s, 150)
	must(t, err)
	if len(gone) != 2 || gone[0].Key[0] != 2 || gone[1].Key[0] != 3 {
		t.Fatalf("evicted %v", keysOf(gone))
	}
	if _, err := s.GetCache(ctx, key(1)); err != nil {
		t.Fatalf("pinned audio evicted: %v", err)
	}
	// Once the chapter is delivered the audio is no longer pinned.
	_, _ = s.MarkChapterReady(ctx, "job-1", 0)
	_, _ = s.MarkChapterDelivered(ctx, "job-1", 0)
	gone, err = evict(s, 0)
	must(t, err)
	if len(gone) != 1 || gone[0].Key[0] != 1 {
		t.Fatalf("after delivery %v", keysOf(gone))
	}
}

func keysOf(es []store.CacheEntry) []byte {
	out := make([]byte, len(es))
	for i, e := range es {
		out[i] = e.Key[0]
	}
	return out
}

func testDeleteStale(t *testing.T, s store.Store) {
	must(t, s.PutCache(ctx, entry(1, 100)))
	cands, err := s.EvictionCandidates(ctx, 0)
	must(t, err)
	if len(cands) != 1 {
		t.Fatalf("candidates %d", len(cands))
	}
	time.Sleep(2 * time.Millisecond)
	_, err = s.GetCache(ctx, key(1)) // used again between the two phases
	must(t, err)
	if ok, err := s.DeleteCacheEntry(ctx, cands[0].Key, cands[0].LastUsedAt); err != nil || ok {
		t.Fatalf("stale delete: %v %v", ok, err)
	}
	if _, err := s.GetCache(ctx, key(1)); err != nil {
		t.Fatal("entry deleted although used again")
	}
}

func testDoneJobKept(t *testing.T, s store.Store) {
	queuedJob(t, s, "job-1", "a.")
	if ok, err := s.FinishJob(ctx, "job-1"); err != nil || !ok {
		t.Fatalf("finish: %v %v", ok, err)
	}
	_, _ = s.MarkChapterReady(ctx, "job-1", 0) // pushed, phone away
	if n, err := s.DeleteJobsBefore(ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("deleted a done job with an unacked chapter: %d %v", n, err)
	}
	_, _ = s.MarkChapterDelivered(ctx, "job-1", 0)
	if n, err := s.DeleteJobsBefore(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("fully delivered job kept: %d %v", n, err)
	}
}

func testCancelDone(t *testing.T, s store.Store) {
	queuedJob(t, s, "job-1", "a.")
	_, _ = s.FinishJob(ctx, "job-1")
	must(t, s.CancelJob(ctx, "job-1"))
	j, _ := s.GetJob(ctx, "job-1")
	ss, _ := s.ChapterSentences(ctx, "job-1", 0)
	if j.Status != store.JobDone || !ss[0].HasText {
		t.Fatalf("cancel changed a done job: %s hasText=%v", j.Status, ss[0].HasText)
	}
}

func testActivityBumps(t *testing.T, s store.Store) {
	j, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	time.Sleep(5 * time.Millisecond)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("a.")))
	after, _ := s.GetJob(ctx, "job-1")
	if !after.UpdatedAt.After(j.UpdatedAt) {
		t.Fatal("AddChapter did not bump updated_at")
	}
}
