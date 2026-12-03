package models

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type entry struct {
	name, body string
	link       bool
}

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(e.name, "/") {
			h.Typeflag, h.Size, h.Mode = tar.TypeDir, 0, 0o755
		}
		if e.link {
			h.Typeflag, h.Size, h.Linkname = tar.TypeSymlink, 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

var goodEntries = []entry{
	{name: "top/"},
	{name: "top/model.onnx", body: "MODEL"},
	{name: "top/tokens.txt", body: "a 1\nb 2\n"},
	{name: "top/espeak-ng-data/"},
	{name: "top/espeak-ng-data/en_dict", body: "dict"},
	{name: "top/README.md", body: "not kept"},
	{name: "top/other-model.onnx", body: "not kept either"},
}

func manifest(archive []byte) Manifest {
	return Manifest{
		ID: "test-model", Engine: "sherpa", Kind: "vits", Version: "1", SampleRate: 22050,
		Archive: Archive{URL: "https://example.invalid/m.tar.gz", SHA256: sum(archive)},
		Keep:    []string{"model.onnx", "tokens.txt", "espeak-ng-data"},
		Files:   []PinnedFile{{Path: "model.onnx", SHA256: sum([]byte("MODEL"))}},
		Config:  map[string]string{"model": "model.onnx", "tokens": "tokens.txt", "dataDir": "espeak-ng-data"},
		Voices:  []Voice{{Key: "lessac", SID: 0}},
	}
}

func writeArchive(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func install(t *testing.T, entries ...entry) (Installer, Manifest) {
	t.Helper()
	a := tarGz(t, entries...)
	m := manifest(a)
	in := Installer{Dir: t.TempDir()}
	if err := in.InstallArchive(m, writeArchive(t, a)); err != nil {
		t.Fatal(err)
	}
	return in, m
}

func TestValidate(t *testing.T) {
	good := manifest([]byte("x"))
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Manifest){
		"bad id":          func(m *Manifest) { m.ID = "../evil" },
		"http url":        func(m *Manifest) { m.Archive.URL = "http://x/y" },
		"short sha":       func(m *Manifest) { m.Archive.SHA256 = "abc" },
		"no keep":         func(m *Manifest) { m.Keep = nil },
		"keep traversal":  func(m *Manifest) { m.Keep = []string{"../x"} },
		"pin outside":     func(m *Manifest) { m.Files = []PinnedFile{{Path: "README.md", SHA256: sum(nil)}} },
		"config outside":  func(m *Manifest) { m.Config["lexicon"] = "lexicon.txt" },
		"duplicate voice": func(m *Manifest) { m.Voices = append(m.Voices, Voice{Key: "lessac"}) },
		"no voices":       func(m *Manifest) { m.Voices = nil },
		"no rate":         func(m *Manifest) { m.SampleRate = 0 },
	}
	for name, mutate := range cases {
		m := manifest([]byte("x"))
		m.Config = map[string]string{"model": "model.onnx"}
		mutate(&m)
		if m.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestInstallKeepsOnlyListedEntries(t *testing.T) {
	in, m := install(t, goodEntries...)
	if err := in.Verify(m); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(in.Path(m, "README.md")); !os.IsNotExist(err) {
		t.Fatal("unkept file installed")
	}
	b, err := os.ReadFile(in.Path(m, "espeak-ng-data/en_dict"))
	if err != nil || string(b) != "dict" {
		t.Fatalf("nested kept file: %q %v", b, err)
	}
	if entries, _ := os.ReadDir(in.Dir); len(entries) != 1 {
		t.Fatalf("staging left behind: %d entries", len(entries))
	}
}

func TestArchiveMismatchRefused(t *testing.T) {
	a := tarGz(t, goodEntries...)
	m := manifest(a)
	m.Archive.SHA256 = sum([]byte("something else"))
	in := Installer{Dir: t.TempDir()}
	if err := in.InstallArchive(m, writeArchive(t, a)); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(in.ModelDir(m.ID)); !os.IsNotExist(err) {
		t.Fatal("model installed from a mismatching archive")
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	cases := map[string]func(Installer, Manifest) error{
		"corrupt": func(in Installer, m Manifest) error {
			return os.WriteFile(in.Path(m, "tokens.txt"), []byte("evil"), 0o600)
		},
		"missing": func(in Installer, m Manifest) error { return os.Remove(in.Path(m, "tokens.txt")) },
		"extra": func(in Installer, m Manifest) error {
			return os.WriteFile(in.Path(m, "planted.so"), []byte("x"), 0o600)
		},
	}
	for name, tamper := range cases {
		in, m := install(t, goodEntries...)
		if err := tamper(in, m); err != nil {
			t.Fatal(err)
		}
		if err := in.Verify(m); err == nil {
			t.Errorf("%s: verify passed", name)
		}
	}
}

func TestVerifyChecksManifestPins(t *testing.T) {
	in, m := install(t, goodEntries...)
	m.Files[0].SHA256 = sum([]byte("other"))
	if err := in.Verify(m); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRefusesManifestChange(t *testing.T) {
	in, m := install(t, goodEntries...)
	m.Archive.SHA256 = sum([]byte("new release"))
	if err := in.Verify(m); err == nil {
		t.Fatal("old install accepted for a new archive pin")
	}
}

func TestUnsafeArchives(t *testing.T) {
	cases := map[string][]entry{
		"symlink":       {{name: "top/"}, {name: "top/model.onnx", link: true}, {name: "top/tokens.txt", body: "t"}, {name: "top/espeak-ng-data/x", body: "x"}},
		"missing entry": {{name: "top/model.onnx", body: "MODEL"}, {name: "top/espeak-ng-data/x", body: "x"}},
	}
	for name, entries := range cases {
		a := tarGz(t, entries...)
		m := manifest(a)
		m.Files = nil
		in := Installer{Dir: t.TempDir()}
		if err := in.InstallArchive(m, writeArchive(t, a)); err == nil {
			t.Errorf("%s: installed", name)
		}
	}
}

func TestTraversalEntriesNeverEscape(t *testing.T) {
	outside := t.TempDir()
	dir := filepath.Join(outside, "models")
	entries := append([]entry{{name: "top/../../evil.txt", body: "x"}, {name: "../escape.txt", body: "y"}}, goodEntries...)
	a := tarGz(t, entries...)
	m := manifest(a)
	in := Installer{Dir: dir}
	if err := in.InstallArchive(m, writeArchive(t, a)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(outside, "evil.txt"), filepath.Join(outside, "escape.txt"), filepath.Join(dir, "evil.txt")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s written", p)
		}
	}
}

func TestFetchDownloadsOnceAndReportsHTTPErrors(t *testing.T) {
	a := tarGz(t, goodEntries...)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(a)
	}))
	defer srv.Close()
	m := manifest(a)
	m.Archive.URL = srv.URL + "/m.tar.gz"
	in := Installer{Dir: t.TempDir(), Client: srv.Client()}
	ctx := context.Background()

	if got, err := in.Fetch(ctx, m, false); err != nil || !got {
		t.Fatalf("first fetch: %v %v", got, err)
	}
	if got, err := in.Fetch(ctx, m, false); err != nil || got {
		t.Fatalf("second fetch downloaded again: %v %v", got, err)
	}
	if got, err := in.Fetch(ctx, m, true); err != nil || !got {
		t.Fatalf("forced fetch: %v %v", got, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits %d", hits.Load())
	}
	m.ID, m.Archive.URL = "other", srv.URL+"/missing"
	if _, err := in.Fetch(ctx, m, false); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404: %v", err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(in.Dir, ".*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestRepoManifestsAreValid(t *testing.T) {
	all, err := LoadDir(filepath.Join("..", "..", "models"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]Manifest{}
	for _, m := range all {
		ids[m.ID] = m
	}
	k, ok := ids["kokoro-v1_0-int8"]
	if !ok {
		t.Fatal("kokoro manifest missing")
	}
	// The sids must match ABook's NeuralModels.kt (Kokoro v1.0, 54 speakers).
	want := map[string]int{"af_heart": 3, "af_bella": 2, "am_michael": 16, "am_fenrir": 14}
	for key, sid := range want {
		if v, ok := k.Voice(key); !ok || v.SID != sid {
			t.Errorf("kokoro %s: got %+v", key, v)
		}
	}
	if p, ok := ids["piper-lessac-medium"]; !ok || p.SampleRate != 22050 {
		t.Errorf("piper manifest: %+v", p)
	}
}

func TestSelect(t *testing.T) {
	all := []Manifest{{ID: "a"}, {ID: "b"}}
	if got, _ := Select(all, nil); len(got) != 2 {
		t.Fatal("empty selection should return all")
	}
	if _, err := Select(all, []string{"zzz"}); err == nil {
		t.Fatal("unknown id accepted")
	}
}

func TestFind(t *testing.T) {
	all := []Manifest{{ID: "kokoro-v1_0-int8", AppModel: "kokoro"}, {ID: "piper-lessac-medium", AppModel: "piper"}}
	for name, want := range map[string]string{"kokoro": "kokoro-v1_0-int8", "piper-lessac-medium": "piper-lessac-medium"} {
		if m, err := Find(all, name); err != nil || m.ID != want {
			t.Errorf("%s: %v %v", name, m.ID, err)
		}
	}
	if _, err := Find(all, "xtts"); err == nil {
		t.Error("unknown accepted")
	}
	if _, err := Find(append(all, Manifest{ID: "k2", AppModel: "kokoro"}), "kokoro"); err == nil {
		t.Error("ambiguous accepted")
	}
}
