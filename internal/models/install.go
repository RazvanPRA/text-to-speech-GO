package models

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// LockFile is written into an installed model's folder.
const LockFile = ".abook-voice.lock.json"

// Size guards against corrupt or hostile archives.
const (
	maxArchiveBytes   = 2 << 30 // 2 GiB download
	maxExtractedBytes = 4 << 30 // 4 GiB after decompression
)

// ErrMismatch is returned when a hash does not match its pin.
var ErrMismatch = errors.New("sha256 mismatch")

// Lock records what was installed and the hash of every file.
type Lock struct {
	ID            string            `json:"id"`
	Version       string            `json:"version"`
	ArchiveSHA256 string            `json:"archiveSha256"`
	Files         map[string]string `json:"files"` // slash path -> sha256
}

// Installer fetches and verifies models under Dir (one folder per model).
type Installer struct {
	Dir    string
	Client *http.Client
}

// ModelDir is where a model's files live.
func (in Installer) ModelDir(id string) string { return filepath.Join(in.Dir, id) }

// Path returns the absolute path of a kept file of an installed model.
func (in Installer) Path(m Manifest, rel string) string {
	return filepath.Join(in.ModelDir(m.ID), filepath.FromSlash(rel))
}

// Fetch installs m unless it already verifies (force reinstalls). It returns
// true when something was downloaded.
func (in Installer) Fetch(ctx context.Context, m Manifest, force bool) (bool, error) {
	if !force {
		if err := in.Verify(m); err == nil {
			return false, nil
		}
	}
	if err := os.MkdirAll(in.Dir, 0o750); err != nil {
		return false, err
	}
	archive, err := in.download(ctx, m)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(archive) }()
	return true, in.InstallArchive(m, archive)
}

// InstallArchive verifies a local archive against the pin and installs it.
func (in Installer) InstallArchive(m Manifest, archive string) error {
	sum, err := fileSHA256(archive)
	if err != nil {
		return err
	}
	if sum != m.Archive.SHA256 {
		return fmt.Errorf("%s archive: %w (got %s)", m.ID, ErrMismatch, sum)
	}
	staging := filepath.Join(in.Dir, "."+m.ID+".staging-"+randHex())
	defer func() { _ = os.RemoveAll(staging) }()
	if err := extract(archive, staging, m); err != nil {
		return fmt.Errorf("%s: extract: %w", m.ID, err)
	}
	lock, err := buildLock(m, staging, sum)
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(staging, LockFile), lock); err != nil {
		return err
	}
	final := in.ModelDir(m.ID)
	old := final + ".old-" + randHex()
	if err := os.Rename(final, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, final); err != nil {
		_ = os.Rename(old, final)
		return err
	}
	_ = os.RemoveAll(old)
	return in.Verify(m)
}

func (in Installer) download(ctx context.Context, m Manifest) (string, error) {
	client := in.Client
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.Archive.URL, nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: download: %w", m.ID, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: download: HTTP %s", m.ID, res.Status)
	}
	f, err := os.CreateTemp(in.Dir, "."+m.ID+".download-*")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(res.Body, maxArchiveBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxArchiveBytes {
		err = fmt.Errorf("archive larger than %d bytes", maxArchiveBytes)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("%s: download: %w", m.ID, err)
	}
	return f.Name(), nil
}

// extract unpacks the kept entries of the archive's single top folder into dst.
func extract(archive, dst string, m Manifest) error {
	f, err := os.Open(filepath.Clean(archive))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r, err := decompressor(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(r)
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		rel, ok := stripTop(h.Name)
		if !ok || !m.kept(rel) {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return fmt.Errorf("unsafe path in archive: %q", h.Name)
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			total += h.Size
			if total > maxExtractedBytes {
				return fmt.Errorf("archive expands beyond %d bytes", maxExtractedBytes)
			}
			if err := writeFile(target, tr, h.Size); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported entry type %q for %q (links are refused)", h.Typeflag, h.Name)
		}
	}
	for _, k := range m.Keep {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(k))); err != nil {
			return fmt.Errorf("kept entry %q missing from archive", k)
		}
	}
	return nil
}

// decompressor picks bzip2 or gzip from the magic bytes.
func decompressor(f io.Reader) (io.Reader, error) {
	br := bufio.NewReader(f)
	magic, err := br.Peek(3)
	if err != nil {
		return nil, err
	}
	switch {
	case string(magic) == "BZh":
		return bzip2.NewReader(br), nil
	case magic[0] == 0x1f && magic[1] == 0x8b:
		return gzip.NewReader(br)
	default:
		return nil, errors.New("unknown archive format (want .tar.bz2 or .tar.gz)")
	}
}

// stripTop removes the archive's top folder ("kokoro-.../model.onnx" -> "model.onnx").
func stripTop(name string) (string, bool) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	i := strings.IndexByte(name, '/')
	if i < 0 || i == len(name)-1 {
		return "", false
	}
	return name[i+1:], true
}

func writeFile(target string, r io.Reader, size int64) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	out, err := os.OpenFile(filepath.Clean(target), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(r, size))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("%s: short file", target)
	}
	return err
}

func buildLock(m Manifest, dir, archiveSum string) (Lock, error) {
	lock := Lock{ID: m.ID, Version: m.Version, ArchiveSHA256: archiveSum, Files: map[string]string{}}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		sum, err := fileSHA256(p)
		lock.Files[filepath.ToSlash(rel)] = sum
		return err
	})
	return lock, err
}

// Verify recomputes every installed file's hash against the lock and the
// manifest's per-file pins. Extra or missing files fail too.
func (in Installer) Verify(m Manifest) error {
	dir := in.ModelDir(m.ID)
	var lock Lock
	b, err := os.ReadFile(filepath.Join(dir, LockFile)) //nolint:gosec // path built from a validated id
	if err != nil {
		return fmt.Errorf("%s: not installed", m.ID)
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return fmt.Errorf("%s: corrupt lock file: %w", m.ID, err)
	}
	if lock.ArchiveSHA256 != m.Archive.SHA256 {
		return fmt.Errorf("%s: installed from another archive (manifest changed): run models fetch", m.ID)
	}
	got, err := buildLock(m, dir, lock.ArchiveSHA256)
	if err != nil {
		return err
	}
	delete(got.Files, LockFile)
	var errs []error
	for _, rel := range sortedKeys(lock.Files) {
		switch sum, ok := got.Files[rel]; {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: missing", rel))
		case sum != lock.Files[rel]:
			errs = append(errs, fmt.Errorf("%s: %w", rel, ErrMismatch))
		}
	}
	for rel := range got.Files {
		if _, ok := lock.Files[rel]; !ok {
			errs = append(errs, fmt.Errorf("%s: unexpected file", rel))
		}
	}
	for _, pin := range m.Files {
		if got.Files[pin.Path] != pin.SHA256 {
			errs = append(errs, fmt.Errorf("%s: %w with the manifest pin", pin.Path, ErrMismatch))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%s: %w", m.ID, err)
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func randHex() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
