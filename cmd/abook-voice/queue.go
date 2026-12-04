package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
	"github.com/RazvanPRA/text-to-speech-GO/internal/scheduler"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

// startQueue takes the scheduler lock, then runs the NOTIFY listener and the
// workers until ctx ends or stop is called. Without the lock (another server
// on the same database) the workers do not start and serve carries on.
func startQueue(ctx context.Context, cfg config.Config, log *slog.Logger, pool *pgxpool.Pool,
	st *pgstore.Store, reg *engine.Registry, as *audiostore.Store, obs scheduler.Observer,
) (stop func(), err error) {
	l := &db.Listener{Pool: pool, Channel: db.QueueChannel, LockKey: db.SchedulerLockKey, Log: log}
	if err := l.Connect(ctx); err != nil {
		if errors.Is(err, db.ErrLocked) {
			log.Warn("queue workers not started", "reason", err.Error())
			return func() {}, nil
		}
		return nil, err
	}
	sched := &scheduler.Scheduler{
		Store: st, Engines: reg, Audio: as, Format: audio.Format(cfg.Audio.Format),
		Config: scheduler.Config(cfg.Queue), Observer: obs, Log: log,
	}
	l.OnLock = sched.SetLockHeld // no new claims while the lock is lost
	qctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		listenerDone := make(chan struct{})
		go func() {
			defer close(listenerDone)
			if err := l.Run(qctx, sched.Notify); err != nil {
				log.Error("queue listener stopped: stopping the workers", "err", err)
				cancel()
			}
		}()
		if err := sched.Run(qctx); err != nil {
			log.Error("queue stopped", "err", err)
		}
		cancel()
		<-listenerDone
		l.Close() // only now: the lock is held until every worker has stopped
	}()
	return func() { cancel(); <-done }, nil
}

// runQueue: abook-voice queue submit|status|cancel. A developer tool that
// works on the database directly; the phone goes through /v1/ws (S6).
func runQueue(ctx context.Context, args []string, out io.Writer) error {
	action, rest := splitAction(args)
	cfg, err := config.Load(os.Getenv("ABV_CONFIG"))
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("ABV_DATABASE_URL is not set")
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.Open(octx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(octx, pool); err != nil {
		return err
	}
	st := pgstore.New(pool)
	switch action {
	case "submit":
		return queueSubmit(ctx, cfg, st, rest, out)
	case "status", "":
		return queueStatus(ctx, st, rest, out)
	case "cancel":
		if len(rest) != 1 {
			return errors.New("usage: queue cancel <jobId>")
		}
		if err := st.CancelJob(ctx, rest[0]); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "cancelled", rest[0])
		return err
	}
	return fmt.Errorf("unknown queue action %q (submit | status | cancel)", action)
}

func queueSubmit(ctx context.Context, cfg config.Config, st *pgstore.Store, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("queue submit", flag.ContinueOnError)
	file := fs.String("f", "", "text file: one sentence per line, a blank line starts a new chapter")
	model := fs.String("m", "fake", "model id or app name (fake, kokoro, piper)")
	voice := fs.String("v", "", "voice key (default: the model's first voice)")
	lang := fs.String("lang", "en-US", "language")
	prio := fs.Int("priority", int(store.PriorityPrepare), "0 now | 1 soon | 2 prepare")
	id := fs.String("id", "", "job id (default: random)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("queue submit: -f file is required")
	}
	p := store.Priority(*prio) //nolint:gosec // checked by Valid
	if *prio < 0 || !p.Valid() {
		return store.ErrInvalidPriority
	}
	modelID, voiceKey, err := resolveModel(cfg, *model, *voice)
	if err != nil {
		return err
	}
	chapters, err := readChapters(*file, cfg.Limits)
	if err != nil {
		return err
	}
	if *id == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		*id = "cli-" + hex.EncodeToString(b)
	}
	if _, created, err := st.CreateJob(ctx, store.NewJob{
		ID: *id, BookID: "cli", // not the file name: it is often the book's title
		Model: modelID, Voice: voiceKey, Lang: *lang,
		Priority: p, ChapterCount: len(chapters),
	}); err != nil {
		return err
	} else if !created {
		return fmt.Errorf("job %s already exists", *id)
	}
	abandon := func(err error) error { // do not leave text behind in an open job
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return errors.Join(err, st.CancelJob(cctx, *id))
	}
	for ch, in := range chapters {
		if err := st.AddChapter(ctx, *id, ch, in); err != nil {
			return abandon(err)
		}
	}
	j, err := st.CloseJob(ctx, *id)
	if err != nil {
		return abandon(err)
	}
	_, err = fmt.Fprintf(out, "%s queued: model=%s voice=%s chapters=%d sentences=%d\n", j.ID, j.Model, j.Voice, len(chapters), j.Total)
	return err
}

// resolveModel maps an app name to the registry id and checks the voice.
// "fake" needs no manifest.
func resolveModel(cfg config.Config, name, voice string) (string, string, error) {
	if name == "fake" {
		if voice == "" {
			voice = "fake-a"
		}
		return "fake", voice, nil
	}
	all, err := models.LoadDir(cfg.ManifestsDir)
	if err != nil {
		return "", "", err
	}
	m, err := models.Find(all, name)
	if err != nil {
		return "", "", err
	}
	if voice == "" {
		voice = m.Voices[0].Key
	}
	if _, ok := m.Voice(voice); !ok {
		return "", "", fmt.Errorf("%s has no voice %q", m.ID, voice)
	}
	return m.ID, voice, nil
}

// readChapters splits a text file into chapters of sentences. Errors name
// the line number, never its text.
func readChapters(path string, lim config.Limits) ([][]store.SentenceInput, error) {
	f, err := os.Open(filepath.Clean(path)) //nolint:gosec // operator-supplied input file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var (
		chapters [][]store.SentenceInput
		cur      []store.SentenceInput
		total    int
	)
	flush := func() {
		if len(cur) > 0 {
			chapters = append(chapters, cur)
			cur = nil
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			flush()
			continue
		}
		if utf8.RuneCountInString(line) > lim.MaxSentenceChars {
			return nil, fmt.Errorf("line %d: longer than %d characters", n, lim.MaxSentenceChars)
		}
		if !store.ValidText(line) {
			return nil, fmt.Errorf("line %d: %w", n, store.ErrInvalidText)
		}
		if total++; total > lim.MaxJobSentences {
			return nil, fmt.Errorf("more than %d sentences", lim.MaxJobSentences)
		}
		cur = append(cur, store.SentenceInput{Idx: len(cur), Text: line})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flush()
	if len(chapters) == 0 {
		return nil, errors.New("no sentences in the file")
	}
	return chapters, nil
}

func queueStatus(ctx context.Context, st *pgstore.Store, args []string, out io.Writer) error {
	var jobs []store.Job
	if len(args) > 0 {
		j, err := st.GetJob(ctx, args[0])
		if err != nil {
			return fmt.Errorf("job %s: %w", args[0], err)
		}
		jobs = []store.Job{j}
	} else {
		var err error
		if jobs, err = st.ListJobsByDevice(ctx, ""); err != nil {
			return err
		}
	}
	for _, j := range jobs {
		chs, err := st.ListChapters(ctx, j.ID)
		if err != nil {
			return err
		}
		count := map[store.ChapterStatus]int{}
		for _, c := range chs {
			count[c.Status]++
		}
		fmt.Fprintf(out, "%s  %-9s %d/%d  model=%s voice=%s  chapters: %d ready, %d delivered, %d failed, %d to do\n",
			j.ID, j.Status, j.Done, j.Total, j.Model, j.Voice, count[store.ChapterReady], count[store.ChapterDelivered],
			count[store.ChapterFailed], count[store.ChapterPending]+count[store.ChapterSynth])
		if len(args) > 0 {
			for _, c := range chs {
				fmt.Fprintf(out, "  chapter %3d  %-9s %d/%d\n", c.Idx, c.Status, c.Done, c.SentenceCount)
			}
		}
	}
	if len(jobs) == 0 {
		_, err := fmt.Fprintln(out, "no jobs")
		return err
	}
	return nil
}
