// Package models reads voice-model manifests (models/<id>/model.yaml),
// downloads their pinned archives, and verifies the installed files.
//
// Trust chain: the archive's SHA-256 is pinned in the manifest. After a
// verified download, the SHA-256 of every installed file is written to a lock
// file. `verify` recomputes them and also checks any per-file pins from the
// manifest, so a corrupted or swapped file is always refused.
package models

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ManifestFile is the manifest's file name inside models/<id>/.
const ManifestFile = "model.yaml"

// Manifest describes one model.
type Manifest struct {
	ID         string            `yaml:"id"`
	Engine     string            `yaml:"engine"` // sherpa | sidecar | command
	Kind       string            `yaml:"kind"`   // kokoro | vits | matcha | ...
	AppModel   string            `yaml:"appModel"`
	Version    string            `yaml:"version"`
	License    string            `yaml:"license"`
	Notes      string            `yaml:"notes"`
	SampleRate int               `yaml:"sampleRate"`
	Languages  []string          `yaml:"languages"`
	Archive    Archive           `yaml:"archive"`
	Keep       []string          `yaml:"keep"`
	Files      []PinnedFile      `yaml:"files"`
	Config     map[string]string `yaml:"config"`
	Voices     []Voice           `yaml:"voices"`
	Defaults   Defaults          `yaml:"defaults"`
}

// Archive is the pinned download.
type Archive struct {
	URL    string `yaml:"url"`
	SHA256 string `yaml:"sha256"`
}

// PinnedFile is an optional per-file pin checked by verify.
type PinnedFile struct {
	Path   string `yaml:"path"`
	SHA256 string `yaml:"sha256"`
}

// Voice maps the app's voice key to the model's speaker id.
type Voice struct {
	Key  string `yaml:"key"`
	SID  int    `yaml:"sid"`
	Name string `yaml:"name"`
}

// Defaults are the runtime settings used when config.yaml sets none.
type Defaults struct {
	Instances  int    `yaml:"instances"`
	NumThreads int    `yaml:"numThreads"`
	Provider   string `yaml:"provider"`
}

// fileConfigKeys are config entries that name files or folders of the model.
var fileConfigKeys = map[string]bool{"model": true, "voices": true, "tokens": true, "lexicon": true, "dataDir": true}

var (
	idRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate checks a manifest before anything is downloaded.
func (m Manifest) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !idRE.MatchString(m.ID) {
		add("id %q: lowercase letters, digits, '.', '_' or '-' only", m.ID)
	}
	if m.Engine == "" || m.Kind == "" {
		add("engine and kind are required")
	}
	if m.SampleRate <= 0 {
		add("sampleRate must be positive")
	}
	if !strings.HasPrefix(m.Archive.URL, "https://") {
		add("archive.url must be https")
	}
	if !sha256RE.MatchString(m.Archive.SHA256) {
		add("archive.sha256 must be 64 lowercase hex characters")
	}
	if len(m.Keep) == 0 {
		add("keep must list at least one entry")
	}
	for _, k := range m.Keep {
		if !filepath.IsLocal(k) {
			add("keep entry %q is not a local path", k)
		}
	}
	for _, f := range m.Files {
		if !sha256RE.MatchString(f.SHA256) || !m.kept(f.Path) {
			add("files entry %q: needs a sha256 and must be inside keep", f.Path)
		}
	}
	for k, v := range m.Config {
		if fileConfigKeys[k] && !m.kept(v) {
			add("config %s=%q is not inside keep", k, v)
		}
	}
	seen := map[string]bool{}
	for _, v := range m.Voices {
		if v.Key == "" || seen[v.Key] || v.SID < 0 {
			add("voice %q: empty, duplicate or negative sid", v.Key)
		}
		seen[v.Key] = true
	}
	if len(m.Voices) == 0 {
		add("at least one voice is required")
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("manifest %s: %w", m.ID, err)
	}
	return nil
}

// kept reports whether rel is a keep entry or lies under one.
func (m Manifest) kept(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(rel))
	for _, k := range m.Keep {
		k = filepath.ToSlash(filepath.Clean(k))
		if rel == k || strings.HasPrefix(rel, k+"/") {
			return true
		}
	}
	return false
}

// Voice returns the voice with this key.
func (m Manifest) Voice(key string) (Voice, bool) {
	for _, v := range m.Voices {
		if v.Key == key {
			return v, true
		}
	}
	return Voice{}, false
}

// LoadDir reads every models/<id>/model.yaml under dir, sorted by id.
func LoadDir(dir string) ([]Manifest, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read manifests: %w", err)
	}
	var out []Manifest
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name(), ManifestFile)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			continue
		}
		m, err := LoadFile(p)
		if err != nil {
			return nil, err
		}
		if m.ID != e.Name() {
			return nil, fmt.Errorf("%s: id %q must match its folder", p, m.ID)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// LoadFile reads and validates one manifest.
func LoadFile(path string) (Manifest, error) {
	b, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // manifests ship with the server
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", path, err)
	}
	return m, m.Validate()
}

// Select returns the manifests with the given ids (all when ids is empty).
func Select(all []Manifest, ids []string) ([]Manifest, error) {
	if len(ids) == 0 {
		return all, nil
	}
	byID := map[string]Manifest{}
	for _, m := range all {
		byID[m.ID] = m
	}
	out := make([]Manifest, 0, len(ids))
	for _, id := range ids {
		m, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("unknown model %q", id)
		}
		out = append(out, m)
	}
	return out, nil
}

// Find returns the manifest whose id or appModel ("kokoro", "piper") is name.
func Find(all []Manifest, name string) (Manifest, error) {
	var hits []Manifest
	for _, m := range all {
		if m.ID == name {
			return m, nil
		}
		if m.AppModel != "" && m.AppModel == name {
			hits = append(hits, m)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Manifest{}, fmt.Errorf("unknown model %q", name)
	default:
		return Manifest{}, fmt.Errorf("model %q is ambiguous: use its id", name)
	}
}
