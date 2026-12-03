package sherpa

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
)

const manifestsDir = "../../../models"

func manifest(t *testing.T, id string) models.Manifest {
	t.Helper()
	all, err := models.LoadDir(manifestsDir)
	if err != nil {
		t.Fatal(err)
	}
	sel, err := models.Select(all, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	return sel[0]
}

// TestConfigMatchesApp pins the settings ABook's NeuralModels.kt uses.
func TestConfigMatchesApp(t *testing.T) {
	k, err := Config(manifest(t, "kokoro-v1_0-int8"), "/m/k", Options{})
	if err != nil {
		t.Fatal(err)
	}
	kc := k.Model.Kokoro
	if kc.Model != filepath.Join("/m/k", "model.int8.onnx") || kc.Voices != filepath.Join("/m/k", "voices.bin") ||
		kc.Lexicon != filepath.Join("/m/k", "lexicon-us-en.txt") || kc.DataDir != filepath.Join("/m/k", "espeak-ng-data") ||
		kc.Lang != "en-us" || kc.LengthScale != 1 {
		t.Errorf("kokoro: %+v", kc)
	}
	if k.MaxNumSentences != 1 || k.Model.Provider != "cpu" || k.Model.NumThreads != 4 || k.Model.Debug != 0 {
		t.Errorf("kokoro runtime: %+v", k)
	}
	p, err := Config(manifest(t, "piper-lessac-medium"), "/m/p", Options{NumThreads: 3, Provider: "cuda"})
	if err != nil {
		t.Fatal(err)
	}
	pc := p.Model.Vits
	if pc.Model != filepath.Join("/m/p", "en_US-lessac-medium.onnx") || pc.NoiseScale != 0.667 || pc.NoiseScaleW != 0.8 ||
		pc.LengthScale != 1 || pc.Lexicon != "" {
		t.Errorf("piper: %+v", pc)
	}
	if p.Model.NumThreads != 3 || p.Model.Provider != "cuda" {
		t.Errorf("options not applied: %+v", p.Model)
	}
}

func TestConfigRejectsBadManifests(t *testing.T) {
	m := manifest(t, "piper-lessac-medium")
	m.Kind = "matcha"
	if _, err := Config(m, "/x", Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	m = manifest(t, "piper-lessac-medium")
	m.Config = map[string]string{"model": "en_US-lessac-medium.onnx", "tokens": "tokens.txt", "noiseScale": "NaN"}
	if _, err := Config(m, "/x", Options{}); err == nil {
		t.Fatal("bad scale accepted")
	}
}

// installed returns the models folder when the real models are available
// (ABV_TEST_MODELS_DIR, set by docker-compose for ./dev.sh check).
func installed(t *testing.T, id string) (models.Manifest, string) {
	t.Helper()
	root := os.Getenv("ABV_TEST_MODELS_DIR")
	if root == "" {
		t.Skip("ABV_TEST_MODELS_DIR not set")
	}
	m := manifest(t, id)
	in := models.Installer{Dir: root}
	if err := in.Verify(m); err != nil {
		t.Skipf("%s not installed (./dev.sh models fetch): %v", id, err)
	}
	return m, in.ModelDir(id)
}

func TestSynthesizeInstalledModels(t *testing.T) {
	for _, tc := range []struct{ id, voice string }{
		{"kokoro-v1_0-int8", "af_heart"},
		{"piper-lessac-medium", "lessac"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			m, dir := installed(t, tc.id)
			md, err := New(m, dir, Options{NumThreads: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = md.Close() }()
			ctx := context.Background()
			a, err := md.Synthesize(ctx, engine.Request{Voice: tc.voice, Text: "Hello from the voice server."})
			if err != nil {
				t.Fatal(err)
			}
			if a.SampleRate != m.SampleRate {
				t.Fatalf("rate %d", a.SampleRate)
			}
			if d := a.DurationMs(); d < 800 || d > 5000 {
				t.Fatalf("duration %d ms", d)
			}
			var peak, sq float64
			for _, s := range a.Samples {
				peak = math.Max(peak, math.Abs(float64(s)))
				sq += float64(s) * float64(s)
			}
			rms := math.Sqrt(sq / float64(len(a.Samples)))
			if peak > 1.0001 || peak < 0.1 || rms < 0.01 {
				t.Fatalf("level: peak %.3f rms %.4f", peak, rms)
			}
			for name, req := range map[string]engine.Request{
				"voice": {Voice: "nope", Text: "x"},
				"empty": {Voice: tc.voice, Text: "   "},
				"nul":   {Voice: tc.voice, Text: "a\x00b"},
			} {
				if _, err := md.Synthesize(ctx, req); err == nil {
					t.Errorf("%s: accepted", name)
				}
			}
		})
	}
}

func TestKokoroSidsExist(t *testing.T) {
	m, dir := installed(t, "kokoro-v1_0-int8")
	md, err := New(m, dir, Options{NumThreads: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = md.Close() }()
	if n := md.tts.NumSpeakers(); n != 54 {
		t.Fatalf("kokoro v1.0 has 54 speakers, got %d (wrong archive?)", n)
	}
}

// The marker is made-up words (out of vocabulary for both models).
const stderrMarker = "Zyxquorblat Vrennikoff plimbarescu"

// TestLibraryStderrHasNoText runs the models in a child process and checks
// that sherpa-onnx/espeak-ng write nothing of the text to stderr/stdout
// (that output bypasses slog and would end up in docker logs).
func TestLibraryStderrHasNoText(t *testing.T) {
	if os.Getenv("ABV_STDERR_CHILD") == "1" {
		for _, tc := range []struct{ id, voice string }{{"kokoro-v1_0-int8", "af_heart"}, {"piper-lessac-medium", "lessac"}} {
			m, dir := installed(t, tc.id)
			md, err := New(m, dir, Options{NumThreads: 2})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := md.Synthesize(context.Background(), engine.Request{Voice: tc.voice, Text: stderrMarker + " — «ăîșț» 42%!"}); err != nil {
				t.Fatal(err)
			}
			_ = md.Close()
		}
		return
	}
	installed(t, "kokoro-v1_0-int8")
	installed(t, "piper-lessac-medium")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLibraryStderrHasNoText$", "-test.v")
	cmd.Env = append(os.Environ(), "ABV_STDERR_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestLibraryStderrHasNoText") {
		t.Fatalf("child did not run the models:\n%s", out)
	}
	low := strings.ToLower(string(out))
	for _, w := range strings.Fields(strings.ToLower(stderrMarker)) {
		if strings.Contains(low, w) {
			t.Fatalf("library output contains the text (%q)", w)
		}
	}
}
