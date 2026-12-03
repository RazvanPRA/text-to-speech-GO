package sherpa

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
)

// Parity thresholds per model kind, calibrated by TestParityCalibration:
// Kokoro is stable (residual ~0.04 run to run, ~0.02 through AAC, other voices
// 0.6-0.8), so only AAC and CPU differences remain; VITS adds
// random noise to durations and timbre: two runs of the same sentence differ by
// up to ~0.75 in envelope residual, so for VITS the envelope only catches gross
// mismatches and duration and level carry the check.
var parityThresholds = map[string]audio.Thresholds{
	"kokoro": {MaxDurationDiff: 0.03, MaxLevelDB: 2, MaxEnvResidual: 0.30},
	"vits":   {MaxDurationDiff: 0.15, MaxLevelDB: 3, MaxEnvResidual: 1.0},
}

// aacRoundTrip encodes like the phone's AacCodec (AAC-LC, mono, 48 kbit/s,
// native rate) and decodes back to PCM.
func aacRoundTrip(t *testing.T, a engine.Audio) engine.Audio {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	in, m4a, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "a.m4a"), filepath.Join(dir, "out.wav")
	var buf bytes.Buffer
	if err := audio.WriteWAV(&buf, a.Samples, a.SampleRate); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ff := func(args ...string) {
		if b, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v %s", err, b)
		}
	}
	ff("-i", in, "-c:a", "aac", "-profile:a", "aac_low", "-b:a", "48k", "-ac", "1", m4a)
	ff("-i", m4a, "-ac", "1", "-ar", strconv.Itoa(a.SampleRate), "-c:a", "pcm_s16le", out)
	return readWAV(t, out)
}

func readWAV(t *testing.T, p string) engine.Audio {
	t.Helper()
	f, err := os.Open(filepath.Clean(p))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s, rate, err := audio.ReadWAV(f)
	if err != nil {
		t.Fatal(err)
	}
	return engine.Audio{Samples: s, SampleRate: rate}
}

// The calibration sentence is public text, not book text.
const calibration = "The quick brown fox jumps over the lazy dog, and then it rests beside the river."

// TestParityCalibration proves the parity check can tell a matching voice
// from a different one through the phone's AAC encoding.
func TestParityCalibration(t *testing.T) {
	ctx := context.Background()
	t.Run("kokoro", func(t *testing.T) {
		m, dir := installed(t, "kokoro-v1_0-int8")
		md, err := New(m, dir, Options{NumThreads: 4})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = md.Close() }()
		synth := func(voice string) engine.Audio {
			a, err := md.Synthesize(ctx, engine.Request{Voice: voice, Text: calibration})
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
		ref, again := synth("af_heart"), synth("af_heart")
		if p := audio.Compare(again.Samples, again.SampleRate, ref.Samples, ref.SampleRate); p.EnvResidual > 0.1 || p.DurationRatio < 0.99 || p.DurationRatio > 1.01 {
			t.Errorf("kokoro is not stable between runs: %v", p)
		}
		th := parityThresholds["kokoro"]
		phone := aacRoundTrip(t, ref)
		p := audio.Compare(ref.Samples, ref.SampleRate, phone.Samples, phone.SampleRate)
		t.Logf("same voice through AAC: %v", p)
		if err := p.Check(th); err != nil {
			t.Error(err)
		}
		for _, other := range []string{"am_michael", "af_bella"} {
			o := synth(other)
			p := audio.Compare(o.Samples, o.SampleRate, phone.Samples, phone.SampleRate)
			t.Logf("%s vs af_heart: %v", other, p)
			if p.Check(th) == nil {
				t.Errorf("%s passed as af_heart", other)
			}
		}
	})
	t.Run("vits", func(t *testing.T) {
		m, dir := installed(t, "piper-lessac-medium")
		md, err := New(m, dir, Options{NumThreads: 2})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = md.Close() }()
		a, err := md.Synthesize(ctx, engine.Request{Voice: "lessac", Text: calibration})
		if err != nil {
			t.Fatal(err)
		}
		phone := aacRoundTrip(t, a)
		for i := range 3 { // each run draws new noise
			b, err := md.Synthesize(ctx, engine.Request{Voice: "lessac", Text: calibration})
			if err != nil {
				t.Fatal(err)
			}
			p := audio.Compare(b.Samples, b.SampleRate, phone.Samples, phone.SampleRate)
			t.Logf("run %d vs AAC reference: %v", i, p)
			if err := p.Check(parityThresholds["vits"]); err != nil {
				t.Error(err)
			}
		}
		other, err := md.Synthesize(ctx, engine.Request{Voice: "lessac", Text: "Short and different."})
		if err != nil {
			t.Fatal(err)
		}
		if audio.Compare(other.Samples, other.SampleRate, phone.Samples, phone.SampleRate).Check(parityThresholds["vits"]) == nil {
			t.Error("a different sentence passed")
		}
	})
}

// phoneCase is <name>.json, written by scripts/parity-pull.sh next to
// <name>.txt (the exact sentence) and <name>.wav (the phone's audio), in
// testdata/parity/ (gitignored: it holds book text).
type phoneCase struct {
	Model   string `json:"model"`   // manifest id
	Voice   string `json:"voice"`   // voice key
	PhoneMs int    `json:"phoneMs"` // from the cache file name <sha1>_<ms>.m4a
}

// TestParityWithPhone compares the server's audio with references pulled
// from the phone's AudioCache. It skips when there are none.
func TestParityWithPhone(t *testing.T) {
	cases, _ := filepath.Glob(filepath.Join("testdata", "parity", "*.json"))
	if len(cases) == 0 {
		t.Skip("no phone references: see scripts/parity-pull.sh")
	}
	loaded := map[string]*Model{}
	defer func() {
		for _, m := range loaded {
			_ = m.Close()
		}
	}()
	for _, path := range cases {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}
			var c phoneCase
			if err := json.Unmarshal(b, &c); err != nil {
				t.Fatal(err)
			}
			base := strings.TrimSuffix(path, ".json")
			text, err := os.ReadFile(filepath.Clean(base + ".txt"))
			if err != nil {
				t.Fatal(err)
			}
			m, dir := installed(t, c.Model)
			md := loaded[c.Model]
			if md == nil {
				if md, err = New(m, dir, Options{}); err != nil {
					t.Fatal(err)
				}
				loaded[c.Model] = md
			}
			got, err := md.Synthesize(context.Background(), engine.Request{Voice: c.Voice, Text: strings.TrimRight(string(text), "\r\n")})
			if err != nil {
				t.Fatal(err)
			}
			ref := readWAV(t, base+".wav")
			p := audio.Compare(got.Samples, got.SampleRate, ref.Samples, ref.SampleRate)
			t.Logf("server %d ms, phone %d ms: %v", got.DurationMs(), c.PhoneMs, p)
			th, ok := parityThresholds[m.Kind]
			if !ok {
				t.Fatalf("no parity thresholds for kind %q", m.Kind)
			}
			if err := p.Check(th); err != nil {
				t.Error(err)
			}
			if m.Kind == "kokoro" && c.PhoneMs > 0 {
				if d := got.DurationMs() - c.PhoneMs; d < -max(50, c.PhoneMs/50) || d > max(50, c.PhoneMs/50) {
					t.Errorf("PCM duration %d ms vs the phone's %d ms", got.DurationMs(), c.PhoneMs)
				}
			}
		})
	}
}
