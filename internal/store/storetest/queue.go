package storetest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

var queueCases = []struct {
	name string
	f    func(*testing.T, store.Store)
}{
	{"QueueOrderPriorityBoostModel", testQueueOrder},
	{"QueueConcurrentClaimsNoDuplicates", testQueueConcurrent},
	{"QueueFencing", testQueueFencing},
	{"QueueSettleChapterAndJob", testQueueSettle},
	{"QueueRetryNotBefore", testQueueRetry},
	{"QueueRelease", testQueueRelease},
	{"QueueRecoverClaims", testQueueRecover},
	{"QueueCloseEmpty", testQueueCloseEmpty},
	{"QueueBoostErrors", testQueueBoostErrors},
	{"ExpireIdle", testExpireIdle},
	{"QueueClaimSkipsChapterWithoutPending", testQueueClaimSkipsChapterWithoutPending},
}

// qjob creates and closes a job of model with one chapter per element of
// chapters, whose sentences are named "<id>/<chapter>/<idx>".
func qjob(t *testing.T, s store.Store, id, model string, p store.Priority, chapters ...int) {
	t.Helper()
	nj := newJob(id, "")
	nj.Model, nj.Priority, nj.ChapterCount = model, p, len(chapters)
	_, _, err := s.CreateJob(ctx, nj)
	must(t, err)
	for ch, n := range chapters {
		in := make([]store.SentenceInput, n)
		for i := range in {
			in[i] = store.SentenceInput{Idx: i, Text: fmt.Sprintf("%s/%d/%d", id, ch, i)}
		}
		must(t, s.AddChapter(ctx, id, ch, in))
	}
	_, err = s.CloseJob(ctx, id)
	must(t, err)
}

func claim(t *testing.T, s store.Store, model string) store.Claim {
	t.Helper()
	c, ok, err := s.ClaimNext(ctx, model)
	must(t, err)
	if !ok {
		t.Fatal("nothing to claim")
	}
	return c
}

func noClaim(t *testing.T, s store.Store, model string) {
	t.Helper()
	c, ok, err := s.ClaimNext(ctx, model)
	must(t, err)
	if ok {
		t.Fatalf("unexpected claim %v", c)
	}
}

func complete(t *testing.T, s store.Store, c store.Claim) store.Settled {
	t.Helper()
	r, err := s.CompleteClaim(ctx, c, key(1), 1000)
	must(t, err)
	if !r.Changed {
		t.Fatalf("completion of %v not recorded", c)
	}
	return r
}

func testQueueOrder(t *testing.T, s store.Store) {
	qjob(t, s, "a", "kokoro", store.PriorityPrepare, 1, 1)
	time.Sleep(2 * time.Millisecond)
	qjob(t, s, "b", "kokoro", store.PrioritySoon, 1)
	qjob(t, s, "other", "piper", store.PriorityNow, 1)
	must(t, s.BoostChapter(ctx, "a", 1, store.PriorityNow))

	var got []string
	for range 3 {
		c := claim(t, s, "kokoro")
		got = append(got, c.Text)
		if c.Text != fmt.Sprintf("%s/%d/%d", c.JobID, c.Chapter, c.Idx) || !c.HasText ||
			c.TextSHA1 != store.TextSHA1(c.Text) || c.Attempt != 1 || c.Model != "kokoro" || c.Voice != "af_heart" {
			t.Fatalf("claim %+v", c)
		}
	}
	want := []string{"a/1/0", "b/0/0", "a/0/0"} // boosted chapter, soon job, then prepare
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	noClaim(t, s, "kokoro")
	if c := claim(t, s, "piper"); c.JobID != "other" {
		t.Fatalf("model filter: %v", c)
	}
	chs, _ := s.ListChapters(ctx, "a")
	if chs[1].Boost == nil || *chs[1].Boost != store.PriorityNow || chs[0].Boost != nil {
		t.Fatalf("boost not listed: %+v", chs)
	}
}

func testQueueConcurrent(t *testing.T, s store.Store) {
	qjob(t, s, "big", "kokoro", store.PriorityPrepare, 20, 20, 20)
	var (
		mu       sync.Mutex
		seen     = map[string]int{}
		settled  = map[int]int{}
		finished int
		wg       sync.WaitGroup
		errs     = make(chan error, 8)
	)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, ok, err := s.ClaimNext(ctx, "kokoro")
				if err != nil {
					errs <- err
					return
				}
				if !ok {
					return
				}
				r, err := s.CompleteClaim(ctx, c, key(1), 500)
				if err != nil {
					errs <- err
					return
				}
				mu.Lock()
				seen[c.Text]++
				if r.ChapterSettled {
					settled[c.Chapter]++
				}
				if r.JobFinished {
					finished++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(seen) != 60 {
		t.Fatalf("claimed %d distinct sentences, want 60", len(seen))
	}
	for text, n := range seen {
		if n != 1 {
			t.Fatalf("%s claimed %d times", text, n)
		}
	}
	if finished != 1 || len(settled) != 3 || settled[0] != 1 || settled[1] != 1 || settled[2] != 1 {
		t.Fatalf("settled %v finished %d", settled, finished)
	}
	j, _ := s.GetJob(ctx, "big")
	chs, _ := s.ListChapters(ctx, "big")
	if j.Status != store.JobDone || j.Done != 60 || j.Total != 60 {
		t.Fatalf("job %+v", j)
	}
	for _, c := range chs {
		if c.Status != store.ChapterReady || c.Done != 20 {
			t.Fatalf("chapter %+v", c)
		}
	}
}

func testQueueFencing(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 2)
	c := claim(t, s, "kokoro")
	stale := c
	stale.Attempt = 0
	if r, err := s.CompleteClaim(ctx, stale, key(1), 1); err != nil || r.Changed {
		t.Fatalf("stale attempt completed: %+v %v", r, err)
	}
	complete(t, s, c)
	if r, _ := s.CompleteClaim(ctx, c, key(1), 1); r.Changed {
		t.Fatal("repeat completion counted")
	}
	c2 := claim(t, s, "kokoro")
	must(t, s.CancelJob(ctx, "j"))
	if r, err := s.CompleteClaim(ctx, c2, key(2), 1); err != nil || r.Changed {
		t.Fatalf("completed after cancel: %+v %v", r, err)
	}
	if ok, _ := s.RetryClaim(ctx, c2, "x", time.Now()); ok {
		t.Fatal("retried after cancel")
	}
	if r, _ := s.FailClaim(ctx, c2, "x"); r.Changed {
		t.Fatal("failed after cancel")
	}
	if ok, _ := s.ReleaseClaim(ctx, c2); ok {
		t.Fatal("released after cancel")
	}
	noClaim(t, s, "kokoro")
	j, _ := s.GetJob(ctx, "j")
	if j.Done != 1 || j.Status != store.JobCancelled {
		t.Fatalf("job %+v", j)
	}
}

func testQueueSettle(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 2, 1)
	r := complete(t, s, claim(t, s, "kokoro"))
	if r.ChapterSettled || r.JobFinished || r.ChapterDone != 1 || r.ChapterTotal != 2 || r.JobDone != 1 || r.JobTotal != 3 {
		t.Fatalf("first: %+v", r)
	}
	r = complete(t, s, claim(t, s, "kokoro"))
	if !r.ChapterSettled || r.ChapterStatus != store.ChapterReady || r.JobFinished || r.ChapterDone != 2 {
		t.Fatalf("chapter 0 last: %+v", r)
	}
	last := claim(t, s, "kokoro")
	r, err := s.FailClaim(ctx, last, "engine")
	must(t, err)
	if !r.Changed || !r.ChapterSettled || r.ChapterStatus != store.ChapterFailed || !r.JobFinished || r.JobDone != 2 {
		t.Fatalf("failed last: %+v", r)
	}
	j, _ := s.GetJob(ctx, "j")
	if j.Status != store.JobDone {
		t.Fatalf("job %s", j.Status)
	}
	ss, _ := s.ChapterSentences(ctx, "j", 1)
	if ss[0].Status != "failed" || ss[0].HasText || ss[0].ErrorCode != "engine" {
		t.Fatalf("failed sentence %+v", ss[0])
	}
	ss, _ = s.ChapterSentences(ctx, "j", 0)
	if !ss[0].HasText || ss[0].Status != "done" {
		t.Fatalf("ready chapter lost its text before the ack: %+v", ss[0])
	}
}

func testQueueRetry(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 1)
	c := claim(t, s, "kokoro")
	ok, err := s.RetryClaim(ctx, c, "timeout", time.Now().Add(time.Hour))
	must(t, err)
	if !ok {
		t.Fatal("retry not recorded")
	}
	noClaim(t, s, "kokoro") // waiting for not_before
	ss, _ := s.ChapterSentences(ctx, "j", 0)
	if ss[0].Status != "pending" || ss[0].Attempts != 1 || ss[0].ErrorCode != "timeout" || !ss[0].HasText {
		t.Fatalf("after retry %+v", ss[0])
	}
	if ok, _ := s.RetryClaim(ctx, c, "again", time.Now()); ok {
		t.Fatal("retry of a released claim")
	}

	qjob(t, s, "k", "kokoro", store.PriorityPrepare, 1)
	c = claim(t, s, "kokoro")
	_, err = s.RetryClaim(ctx, c, "timeout", time.Now().Add(-time.Minute))
	must(t, err)
	c2 := claim(t, s, "kokoro")
	if c2.JobID != "k" || c2.Attempt != 2 {
		t.Fatalf("second attempt %+v", c2)
	}
	complete(t, s, c2)
	ss, _ = s.ChapterSentences(ctx, "k", 0)
	if ss[0].ErrorCode != "" {
		t.Fatalf("error code kept after success: %q", ss[0].ErrorCode)
	}
}

func testQueueRelease(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 1)
	c := claim(t, s, "kokoro")
	ok, err := s.ReleaseClaim(ctx, c)
	must(t, err)
	if !ok {
		t.Fatal("release not recorded")
	}
	if c2 := claim(t, s, "kokoro"); c2.Attempt != 1 || c2.Idx != c.Idx {
		t.Fatalf("after release %+v", c2)
	}
}

func testQueueRecover(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 1, 1)
	x := claim(t, s, "kokoro")
	_, err := s.RetryClaim(ctx, x, "timeout", time.Now().Add(-time.Minute))
	must(t, err)
	if x = claim(t, s, "kokoro"); x.Chapter != 0 || x.Attempt != 2 {
		t.Fatalf("x %+v", x)
	}
	y := claim(t, s, "kokoro") // a crash leaves x (2nd attempt) and y (1st) claimed

	requeued, failed, err := s.RecoverClaims(ctx, 2)
	must(t, err)
	if requeued != 1 || failed != 1 {
		t.Fatalf("requeued %d failed %d", requeued, failed)
	}
	ss, _ := s.ChapterSentences(ctx, "j", 0)
	if ss[0].Status != "failed" || ss[0].HasText || ss[0].ErrorCode != "crashed" {
		t.Fatalf("poison sentence %+v", ss[0])
	}
	chs, _ := s.ListChapters(ctx, "j")
	if chs[0].Status != store.ChapterFailed {
		t.Fatalf("chapter 0 %s", chs[0].Status)
	}
	if r, _ := s.CompleteClaim(ctx, y, key(1), 1); r.Changed {
		t.Fatal("pre-crash claim completed after recovery")
	}
	y2 := claim(t, s, "kokoro")
	if y2.Chapter != 1 || y2.Attempt != 2 {
		t.Fatalf("y after recovery %+v", y2)
	}
	if r := complete(t, s, y2); !r.ChapterSettled || !r.JobFinished {
		t.Fatalf("finish %+v", r)
	}
	if requeued, failed, err := s.RecoverClaims(ctx, 2); err != nil || requeued != 0 || failed != 0 {
		t.Fatalf("second recovery %d %d %v", requeued, failed, err)
	}
}

func testQueueCloseEmpty(t *testing.T, s store.Store) {
	_, _, err := s.CreateJob(ctx, newJob("e", ""))
	must(t, err)
	j, err := s.CloseJob(ctx, "e")
	must(t, err)
	if j.Status != store.JobDone {
		t.Fatalf("empty job %s", j.Status)
	}
	_, _, err = s.CreateJob(ctx, newJob("m", ""))
	must(t, err)
	must(t, s.AddChapter(ctx, "m", 0, nil))
	must(t, s.AddChapter(ctx, "m", 1, sentences("x.")))
	_, err = s.CloseJob(ctx, "m")
	must(t, err)
	chs, _ := s.ListChapters(ctx, "m")
	if chs[0].Status != store.ChapterReady || chs[1].Status != store.ChapterPending {
		t.Fatalf("chapters %+v", chs)
	}
}

func testQueueBoostErrors(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 1)
	if err := s.BoostChapter(ctx, "j", 0, 7); !errors.Is(err, store.ErrInvalidPriority) {
		t.Fatalf("bad priority: %v", err)
	}
	if err := s.BoostChapter(ctx, "j", 9, store.PriorityNow); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown chapter: %v", err)
	}
	if err := s.BoostChapter(ctx, "nope", 0, store.PriorityNow); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown job: %v", err)
	}
}

func testExpireIdle(t *testing.T, s store.Store) {
	qjob(t, s, "stuck", "gone-model", store.PriorityPrepare, 2)
	qjob(t, s, "ready", "kokoro", store.PriorityPrepare, 1)
	complete(t, s, claim(t, s, "kokoro")) // chapter 0 of "ready" waits for an ack

	if j, n, err := s.ExpireIdle(ctx, time.Now().Add(-time.Hour)); err != nil || j != 0 || n != 0 {
		t.Fatalf("expired recent work: %d %d %v", j, n, err)
	}
	jobs, text, err := s.ExpireIdle(ctx, time.Now().Add(time.Hour))
	must(t, err)
	if jobs != 1 || text != 3 {
		t.Fatalf("expired %d jobs, %d texts", jobs, text)
	}
	j, _ := s.GetJob(ctx, "stuck")
	ss, _ := s.ChapterSentences(ctx, "stuck", 0)
	if j.Status != store.JobCancelled || ss[0].HasText || ss[0].Status != "cancelled" {
		t.Fatalf("stuck job %s, sentence %s text %v", j.Status, ss[0].Status, ss[0].HasText)
	}
	ss, _ = s.ChapterSentences(ctx, "ready", 0)
	chs, _ := s.ListChapters(ctx, "ready")
	if ss[0].HasText || ss[0].Status != "done" || chs[0].Status != store.ChapterReady {
		t.Fatalf("stale ready chapter: %+v %s", ss[0].Status, chs[0].Status)
	}
	if ok, _ := s.MarkChapterDelivered(ctx, "ready", 0); !ok {
		t.Fatal("a late ack must still work")
	}
}

func testQueueClaimSkipsChapterWithoutPending(t *testing.T, s store.Store) {
	qjob(t, s, "j", "kokoro", store.PriorityPrepare, 1, 2)
	a := claim(t, s, "kokoro") // chapter 0 has no pending sentence left
	b := claim(t, s, "kokoro")
	c := claim(t, s, "kokoro")
	if a.Chapter != 0 || b.Chapter != 1 || b.Idx != 0 || c.Chapter != 1 || c.Idx != 1 {
		t.Fatalf("claims %v %v %v", a, b, c)
	}
	noClaim(t, s, "kokoro")
}
