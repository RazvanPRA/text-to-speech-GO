package storetest

import (
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

var deliveryCases = []struct {
	name string
	f    func(*testing.T, store.Store)
}{
	{"DeliveryChapterAudioAndAcks", testDelivery},
	{"DeliveryCountActiveJobs", testCountActiveJobs},
	{"DeliverySkipsCancelledJobs", testUndeliveredSkipsCancelled},
	{"DeliveryFailedChapterKeepsJobUntilAcked", testFailedChapterKept},
	{"StoredChapterNeverGrows", testStoredChapterNeverGrows},
}

// deviceJob creates and closes a job of device d with one chapter per
// element of chapters; sentence texts are "<id>/<chapter>/<idx>".
func deviceJob(t *testing.T, s store.Store, d, id string, chapters ...int) {
	t.Helper()
	nj := newJob(id, d)
	nj.ChapterCount = len(chapters)
	_, _, err := s.CreateJob(ctx, nj)
	must(t, err)
	for ch, n := range chapters {
		in := make([]store.SentenceInput, n)
		for i := range in {
			in[i] = store.SentenceInput{Idx: i, Text: id + "/" + string(rune('0'+ch)) + "/" + string(rune('0'+i))}
		}
		must(t, s.AddChapter(ctx, id, ch, in))
	}
	_, err = s.CloseJob(ctx, id)
	must(t, err)
}

func testDelivery(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "phone", []byte("hd"))
	must(t, err)
	other, err := s.CreateDevice(ctx, "other", []byte("ho"))
	must(t, err)
	deviceJob(t, s, d.ID, "job-1", 2, 1)

	c := claim(t, s, "kokoro")
	if _, err := s.CompleteClaim(ctx, c, key(7), 1500); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UndeliveredChapters(ctx, d.ID); len(got) != 0 {
		t.Fatalf("unsettled chapter listed: %+v", got)
	}
	complete(t, s, claim(t, s, "kokoro"))
	c = claim(t, s, "kokoro")
	if c.Chapter != 1 {
		t.Fatalf("claimed %v, want chapter 1", c)
	}
	if r, err := s.FailClaim(ctx, c, "engine"); err != nil || !r.ChapterSettled || r.ChapterStatus != store.ChapterFailed {
		t.Fatalf("fail: %+v %v", r, err)
	}

	got, err := s.UndeliveredChapters(ctx, d.ID)
	must(t, err)
	want := []store.ChapterRef{
		{JobID: "job-1", Chapter: 0, Status: store.ChapterReady, SentenceCount: 2},
		{JobID: "job-1", Chapter: 1, Status: store.ChapterFailed, SentenceCount: 1},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("undelivered = %+v, want %+v", got, want)
	}
	if got, _ := s.UndeliveredChapters(ctx, other.ID); len(got) != 0 {
		t.Fatalf("other device sees %+v", got)
	}

	audio, err := s.ChapterAudio(ctx, "job-1", 0)
	must(t, err)
	if len(audio) != 2 {
		t.Fatalf("chapter audio: %+v", audio)
	}
	a0 := audio[0]
	if a0.Idx != 0 || !a0.HasAudio || a0.CacheKey != key(7) || a0.DurationMs != 1500 || a0.Status != "done" ||
		a0.TextSHA1 != store.TextSHA1("job-1/0/0") {
		t.Fatalf("sentence 0: %+v", a0)
	}
	if audio[1].Idx != 1 || !audio[1].HasAudio || audio[1].CacheKey != key(1) {
		t.Fatalf("sentence 1: %+v", audio[1])
	}
	failed, err := s.ChapterAudio(ctx, "job-1", 1)
	must(t, err)
	if len(failed) != 1 || failed[0].HasAudio || failed[0].Status != "failed" || failed[0].ErrorCode != "engine" {
		t.Fatalf("failed chapter audio: %+v", failed)
	}

	// The failed chapter is acked like any other and keeps its status.
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 1); err != nil || !ok {
		t.Fatalf("ack failed chapter: %v %v", ok, err)
	}
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 1); err != nil || ok {
		t.Fatalf("duplicate ack: %v %v", ok, err)
	}
	chs, err := s.ListChapters(ctx, "job-1")
	must(t, err)
	if chs[1].Status != store.ChapterFailed || chs[1].DeliveredAt == nil {
		t.Fatalf("acked failed chapter: %+v", chs[1])
	}
	got, _ = s.UndeliveredChapters(ctx, d.ID)
	if len(got) != 1 || got[0].Chapter != 0 {
		t.Fatalf("after failed ack: %+v", got)
	}
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 0); err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	if got, _ := s.UndeliveredChapters(ctx, d.ID); len(got) != 0 {
		t.Fatalf("after acks: %+v", got)
	}
	ss, err := s.ChapterSentences(ctx, "job-1", 0)
	must(t, err)
	for _, se := range ss {
		if se.HasText {
			t.Fatalf("text kept after ack: idx %d", se.Idx)
		}
	}
}

func testCountActiveJobs(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "phone", []byte("hd"))
	must(t, err)
	_, _, err = s.CreateJob(ctx, newJob("open", d.ID))
	must(t, err)
	deviceJob(t, s, d.ID, "queued", 1)
	deviceJob(t, s, d.ID, "cancelled", 1)
	must(t, s.CancelJob(ctx, "cancelled"))
	deviceJob(t, s, d.ID, "empty-done", 0)
	_, _, err = s.CreateJob(ctx, newJob("unbound", ""))
	must(t, err)
	if n, err := s.CountActiveJobs(ctx, d.ID); err != nil || n != 2 {
		t.Fatalf("active = %d %v, want 2", n, err)
	}
	if n, err := s.CountActiveJobs(ctx, "nobody"); err != nil || n != 0 {
		t.Fatalf("unknown device: %d %v", n, err)
	}
}

func testUndeliveredSkipsCancelled(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "phone", []byte("hd"))
	must(t, err)
	deviceJob(t, s, d.ID, "job-1", 1, 1)
	complete(t, s, claim(t, s, "kokoro"))
	if got, _ := s.UndeliveredChapters(ctx, d.ID); len(got) != 1 {
		t.Fatalf("before cancel: %+v", got)
	}
	must(t, s.CancelJob(ctx, "job-1"))
	if got, _ := s.UndeliveredChapters(ctx, d.ID); len(got) != 0 {
		t.Fatalf("cancelled job still pushed: %+v", got)
	}
}

func testFailedChapterKept(t *testing.T, s store.Store) {
	queuedJob(t, s, "job-1", "a.")
	r, err := s.FailClaim(ctx, claim(t, s, "kokoro"), "engine")
	must(t, err)
	if !r.JobFinished {
		if ok, err := s.FinishJob(ctx, "job-1"); err != nil || !ok {
			t.Fatalf("finish: %v %v", ok, err)
		}
	}
	if n, err := s.DeleteJobsBefore(ctx, time.Now().Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("deleted a done job with an unacked failed chapter: %d %v", n, err)
	}
	if ok, err := s.MarkChapterDelivered(ctx, "job-1", 0); err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	if n, err := s.DeleteJobsBefore(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("acked job kept: %d %v", n, err)
	}
}

func testStoredChapterNeverGrows(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("job-1", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("one.")))
	must(t, s.AddChapter(ctx, "job-1", 0, sentences("one.", "smuggled.", "more.")))
	chs, err := s.ListChapters(ctx, "job-1")
	must(t, err)
	if len(chs) != 1 || chs[0].SentenceCount != 1 {
		t.Fatalf("resend grew the chapter: %+v", chs)
	}
	ss, _ := s.ChapterSentences(ctx, "job-1", 0)
	if len(ss) != 1 {
		t.Fatalf("sentences %d", len(ss))
	}
	// An empty chapter can still be filled once.
	must(t, s.AddChapter(ctx, "job-1", 1, nil))
	must(t, s.AddChapter(ctx, "job-1", 1, sentences("late.")))
	ss, _ = s.ChapterSentences(ctx, "job-1", 1)
	if len(ss) != 1 {
		t.Fatalf("empty chapter not filled: %d", len(ss))
	}
}
