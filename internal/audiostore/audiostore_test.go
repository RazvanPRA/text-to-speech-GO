package audiostore

import (
	"context"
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
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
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
