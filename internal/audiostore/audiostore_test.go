package audiostore

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/sherpa"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
	"github.com/RazvanPRA/text-to-speech-GO/internal/purge"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/memstore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

func tone(rate, n int, amp float64) engine.Audio {
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(amp * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
	}
	return engine.Audio{Samples: s, SampleRate: rate}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Dir: t.TempDir(), Index: memstore.New(time.Now), PeakDB: -1}
}

var base = KeyInput{Model: "kokoro-v1_0-int8", ModelRev: "72c3", Voice: "af_heart", Format: audio.FormatAAC, Text: "Hello."}

func TestKeyChangesWithEveryField(t *testing.T) {
	k := Key(base)
	if Key(base) != k {
		t.Fatal("key not stable")
	}
	for name, mut := range map[string]func(*KeyInput){
		"model":  func(k *KeyInput) { k.Model = "piper-lessac-medium" },
		"rev":    func(k *KeyInput) { k.ModelRev = "9e3f" },
		"voice":  func(k *KeyInput) { k.Voice = "af_bella" },
		"format": func(k *KeyInput) { k.Format = audio.FormatPCM16 },
		"text":   func(k *KeyInput) { k.Text = "Hello!" },
		// length prefixes: moving a character between fields changes the key
		"shift": func(k *KeyInput) { k.Voice, k.Text = "af_heartH", "ello." },
	} {
		in := base
		mut(&in)
		if Key(in) == k {
			t.Errorf("%s: same key", name)
		}
	}
	p := RelPath(k, audio.FormatAAC)
	if !strings.HasSuffix(p, ".m4a") || p[2] != '/' || !strings.HasPrefix(p[3:], p[:2]) || len(p) != 3+64+4 {
		t.Fatalf("path %q", p)
	}
}

func TestPutGetPCM16(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	key := Key(KeyInput{Model: "fake", Voice: "fake-a", Format: audio.FormatPCM16, Text: "x"})
	if _, ok, err := s.Get(ctx, key); ok || err != nil {
		t.Fatalf("empty store: %v %v", ok, err)
	}
	a := tone(24000, 12000, 1.5) // clips: Put must limit the peak, not the caller's slice
	enc, err := s.Put(ctx, key, a, audio.FormatPCM16)
	if err != nil {
		t.Fatal(err)
	}
	if audio.Peak(a.Samples) < 1.4 {
		t.Fatal("Put modified the caller's samples")
	}
	got, ok, err := s.Get(ctx, key)
	if err != nil || !ok {
		t.Fatalf("get: %v %v", ok, err)
	}
	if got.DurationMs != 500 || got.SampleRate != 24000 || len(got.Data) != len(enc.Data) || got.Format != audio.FormatPCM16 {
		t.Fatalf("%+v", got)
	}
	if peak := audio.Peak(pcmToFloat(got.Data)); peak > math.Pow(10, -1.0/20)+1e-3 {
		t.Fatalf("stored peak %.3f above -1 dBFS", peak)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, filepath.FromSlash(RelPath(key, audio.FormatPCM16)))); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(s.Dir, "*", ".tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestMissingOrTruncatedFileIsAMissAndHeals(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	key := Key(base)
	a := tone(24000, 2400, 0.5)
	if _, err := s.Put(ctx, key, a, audio.FormatPCM16); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.Dir, filepath.FromSlash(RelPath(key, audio.FormatPCM16)))
	if err := os.WriteFile(p, []byte("xx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, key); ok || err != nil {
		t.Fatalf("truncated file served: %v %v", ok, err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, key); ok || err != nil {
		t.Fatalf("evicted file served: %v %v", ok, err)
	}
	if _, err := s.Put(ctx, key, a, audio.FormatPCM16); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Get(ctx, key); !ok {
		t.Fatal("not healed")
	}
}

func TestPutAAC(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	s := newStore(t)
	ctx := context.Background()
	key := Key(base)
	enc, err := s.Put(ctx, key, tone(24000, 24000, 0.5), audio.FormatAAC)
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Get(ctx, key)
	if err != nil || !ok || got.Format != audio.FormatAAC || string(got.Data[4:8]) != "ftyp" || len(got.Data) != len(enc.Data) {
		t.Fatalf("%v %v %+v", ok, err, got.Format)
	}
	if !strings.HasSuffix(RelPath(key, audio.FormatAAC), ".m4a") {
		t.Fatal("ext")
	}
}

func TestRejectsPathsOutsideDir(t *testing.T) {
	s := newStore(t)
	if _, err := s.abs("../etc/passwd"); err == nil {
		t.Fatal("traversal accepted")
	}
}

func pcmToFloat(b []byte) []float32 {
	out := make([]float32, len(b)/2)
	for i := range out {
		out[i] = float32(int16(uint16(b[2*i])|uint16(b[2*i+1])<<8)) / 32768 //nolint:gosec // test
	}
	return out
}

// TestWithPostgresAndRealModel stores real Kokoro audio through the Postgres
// index, as the S5 workers will.
func TestWithPostgresAndRealModel(t *testing.T) {
	pg := pgstore.New(dbtest.New(t, false))
	root := os.Getenv("ABV_TEST_MODELS_DIR")
	if root == "" {
		t.Skip("ABV_TEST_MODELS_DIR not set")
	}
	all, err := models.LoadDir("../../models")
	if err != nil {
		t.Fatal(err)
	}
	m, err := models.Find(all, "kokoro")
	if err != nil {
		t.Fatal(err)
	}
	in := models.Installer{Dir: root}
	if err := in.Verify(m); err != nil {
		t.Skipf("kokoro not installed: %v", err)
	}
	md, err := sherpa.New(m, in.ModelDir(m.ID), sherpa.Options{NumThreads: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = md.Close() }()
	ctx := context.Background()
	text := "A sentence for the cache."
	a, err := md.Synthesize(ctx, engine.Request{Voice: "af_heart", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{Dir: t.TempDir(), Index: pg, PeakDB: -1}
	for _, f := range []audio.Format{audio.FormatAAC, audio.FormatPCM16} {
		if f == audio.FormatAAC {
			if _, err := exec.LookPath("ffmpeg"); err != nil {
				continue
			}
		}
		key := Key(KeyInput{Model: m.ID, ModelRev: m.Archive.SHA256, Voice: "af_heart", Format: f, Text: text})
		enc, err := s.Put(ctx, key, a, f)
		if err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Get(ctx, key)
		if err != nil || !ok || got.DurationMs != a.DurationMs() || len(got.Data) != len(enc.Data) {
			t.Fatalf("%s: %v %v %+v", f, ok, err, got.DurationMs)
		}
		t.Logf("%s: %d ms of audio in %d bytes", f, got.DurationMs, len(got.Data))
	}
	total, err := pg.CacheTotalBytes(ctx)
	if err != nil || total == 0 {
		t.Fatalf("index total %d %v", total, err)
	}
}

func TestProfileChangesTheKey(t *testing.T) {
	a, b := newStore(t), newStore(t)
	b.Encoder.AACBitrate = 64000
	if a.Key(base) == b.Key(base) {
		t.Fatal("bitrate change reuses old audio")
	}
	b.Encoder.AACBitrate, b.PeakDB = 0, -3
	if a.Key(base) == b.Key(base) {
		t.Fatal("peak change reuses old audio")
	}
	in := base
	in.Format = audio.FormatPCM16
	b.PeakDB = -1
	if a.Key(in) != b.Key(in) {
		t.Fatal("bitrate must not matter for pcm16")
	}
}

func TestKeyInputNeverPrintsText(t *testing.T) {
	in := base
	in.Text = "A secret sentence from a book."
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "key", in)
	for _, s := range []string{fmt.Sprint(in), fmt.Sprintf("%+v", in), buf.String()} {
		if strings.Contains(s, "secret") {
			t.Fatalf("text printed: %s", s)
		}
	}
}

func TestRowPointingElsewhereIsAMiss(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	k1 := Key(KeyInput{Text: "one", Format: audio.FormatPCM16})
	k2 := Key(KeyInput{Text: "two", Format: audio.FormatPCM16})
	if _, err := s.Put(ctx, k1, tone(24000, 2400, 0.5), audio.FormatPCM16); err != nil {
		t.Fatal(err)
	}
	e, err := s.Index.GetCache(ctx, k1)
	if err != nil {
		t.Fatal(err)
	}
	e.Key = k2 // k2's row points at k1's file
	if err := s.Index.PutCache(ctx, e); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, k2); ok || err != nil {
		t.Fatalf("served another key's file: %v %v", ok, err)
	}
}

func TestPutRefusesNonFiniteAudio(t *testing.T) {
	s := newStore(t)
	a := tone(24000, 2400, 0.5)
	a.Samples[5] = float32(math.Inf(1))
	if _, err := s.Put(context.Background(), Key(base), a, audio.FormatPCM16); err == nil {
		t.Fatal("infinite sample cached")
	}
}

// betweenPhases runs hook right after the purger deletes a row, before it
// removes the file: the exact window the key lock must protect.
type betweenPhases struct {
	*memstore.Store
	hook func()
}

func (b betweenPhases) DeleteCacheEntry(ctx context.Context, key [32]byte, at time.Time) (bool, error) {
	ok, err := b.Store.DeleteCacheEntry(ctx, key, at)
	if ok && b.hook != nil {
		b.hook()
	}
	return ok, err
}

// TestPutDuringEvictionKeepsItsFile: a Put that lands between the purger's
// two phases must end with both its row and its file.
func TestPutDuringEvictionKeepsItsFile(t *testing.T) {
	for _, locked := range []bool{true, false} {
		var locks *keylock.Locks
		if locked {
			locks = keylock.New()
		}
		idx := memstore.New(time.Now)
		s := &Store{Dir: t.TempDir(), Index: idx, PeakDB: -1, Locks: locks}
		ctx := context.Background()
		key := Key(base)
		a := tone(24000, 240, 0.5)
		if _, err := s.Put(ctx, key, a, audio.FormatPCM16); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		hook := func() {
			go func() {
				defer close(done)
				if _, err := s.Put(ctx, key, a, audio.FormatPCM16); err != nil {
					t.Error(err)
				}
			}()
			time.Sleep(50 * time.Millisecond) // without the lock, Put finishes here
		}
		p := &purge.Purger{Store: betweenPhases{idx, hook}, AudioDir: s.Dir, MaxCacheBytes: 1, Locks: locks}
		if _, err := p.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
		_, ok, err := s.Get(ctx, key)
		if locked && (!ok || err != nil) {
			t.Fatalf("with the lock: row without its file (%v)", err)
		}
		if !locked && ok {
			t.Log("without the lock the race did not show this time")
		} else if !locked {
			t.Log("without the lock: row orphaned, as expected (the lock is what prevents it)")
		}
	}
}
