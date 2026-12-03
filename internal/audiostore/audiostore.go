// Package audiostore keeps each synthesized sentence once, as a
// content-addressed file in the audio volume, indexed in audio_cache.
//
// Files: <Dir>/<first 2 hex of key>/<key hex>.m4a (aac) or .pcm (pcm16).
// Put writes the file, then the index row; eviction (internal/purge) deletes
// the row, then the file. Both hold the key's keylock, so eviction never
// removes a file Put just re-wrote. A row whose file is missing or the wrong
// size (a crash, manual deletion) is a miss for Get and is healed by Put.
package audiostore

import (
	"context"
	"crypto/sha1" //nolint:gosec // see KeyInput.String
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// KeyInput is everything that changes the audio of a sentence.
type KeyInput struct {
	Model    string // manifest id, e.g. kokoro-v1_0-int8
	ModelRev string // the model's archive sha256 (a new model = new audio)
	Voice    string
	Format   audio.Format
	Profile  string // encoding settings (Store.Profile): changing them must not reuse old audio
	Text     string
}

// Key hashes k. Fields are length-prefixed so no two inputs collide by
// concatenation; the text only ever leaves as this hash.
func Key(k KeyInput) [32]byte {
	h := sha256.New()
	for _, f := range []string{"abook-voice/audio/v1", k.Model, k.ModelRev, k.Voice, string(k.Format), k.Profile, k.Text} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(f))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// String never shows the text, only its sha1 and length.
func (k KeyInput) String() string {
	sum := sha1.Sum([]byte(k.Text)) //nolint:gosec // an identifier, like the phone's cache key
	return fmt.Sprintf("%s/%s/%s/%s text=sha1:%x/len:%d", k.Model, k.Voice, k.Format, k.Profile, sum, len(k.Text))
}

// LogValue keeps slog from printing the text.
func (k KeyInput) LogValue() slog.Value { return slog.StringValue(k.String()) }

// RelPath is the file of key, relative to the audio directory.
func RelPath(key [32]byte, f audio.Format) string {
	ext := ".pcm"
	if f == audio.FormatAAC {
		ext = ".m4a"
	}
	x := hex.EncodeToString(key[:])
	return x[:2] + "/" + x + ext
}

// Store reads and writes sentence audio.
type Store struct {
	Dir       string           // the audio volume, e.g. /data/audio
	Index     store.CacheStore // audio_cache
	Encoder   audio.Encoder
	PeakDB    float64 // see config.Audio
	MaxGainDB float64
	Locks     *keylock.Locks // shared with the purger
}

// Profile names the encoding settings that shape the stored bytes of f.
// Bump "v1" whenever the encoding pipeline changes.
func (s *Store) Profile(f audio.Format) string {
	p := fmt.Sprintf("v1/peak%g/gain%g", s.PeakDB, s.MaxGainDB)
	if f == audio.FormatAAC {
		br := s.Encoder.AACBitrate
		if br <= 0 {
			br = 48000
		}
		p += fmt.Sprintf("/aac-lc%d", br)
	}
	return p
}

// Key fills in this store's profile and hashes k.
func (s *Store) Key(k KeyInput) [32]byte {
	k.Profile = s.Profile(k.Format)
	return Key(k)
}

// Get returns the stored audio of key, marking it used. ok is false on a
// miss, including a row whose file was evicted or lost.
func (s *Store) Get(ctx context.Context, key [32]byte) (audio.Encoded, bool, error) {
	e, err := s.Index.GetCache(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return audio.Encoded{}, false, nil
	}
	if err != nil {
		return audio.Encoded{}, false, err
	}
	// The path must be the one the key implies: a damaged row cannot point
	// this key at another sentence's file. Such a row is a miss; Put rewrites it.
	f, ferr := audio.ParseFormat(e.Format)
	if ferr != nil || e.Path != RelPath(key, f) {
		return audio.Encoded{}, false, nil
	}
	p, err := s.abs(e.Path)
	if err != nil {
		return audio.Encoded{}, false, err
	}
	data, err := os.ReadFile(p) //nolint:gosec // path checked by abs
	if errors.Is(err, fs.ErrNotExist) {
		return audio.Encoded{}, false, nil
	}
	if err != nil {
		return audio.Encoded{}, false, err
	}
	if int64(len(data)) != e.Bytes {
		return audio.Encoded{}, false, nil // truncated or replaced: re-synthesize
	}
	return audio.Encoded{Format: audio.Format(e.Format), Data: data, SampleRate: e.SampleRate, DurationMs: e.DurationMs}, true, nil
}

// Put limits the peak, encodes a in format f, writes the file atomically and
// indexes it. a.Samples is not modified.
func (s *Store) Put(ctx context.Context, key [32]byte, a engine.Audio, f audio.Format) (audio.Encoded, error) {
	samples := append([]float32(nil), a.Samples...)
	audio.Normalize(samples, s.PeakDB, s.MaxGainDB)
	enc, err := s.Encoder.Encode(ctx, samples, a.SampleRate, f)
	if err != nil {
		return audio.Encoded{}, err
	}
	rel := RelPath(key, f)
	unlock := s.Locks.Lock(key)
	defer unlock()
	if err := s.write(rel, enc.Data); err != nil {
		return audio.Encoded{}, err
	}
	err = s.Index.PutCache(ctx, store.CacheEntry{
		Key: key, Path: rel, Bytes: int64(len(enc.Data)),
		SampleRate: enc.SampleRate, DurationMs: enc.DurationMs, Format: string(f),
	})
	if err != nil {
		return audio.Encoded{}, fmt.Errorf("index audio: %w", err)
	}
	return enc, nil
}

func (s *Store) abs(rel string) (string, error) {
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", errors.New("audio path outside the audio directory")
	}
	return filepath.Join(s.Dir, filepath.FromSlash(rel)), nil
}

// write stores data at rel via a temporary file, fsync and rename, so a
// reader never sees a partial file.
func (s *Store) write(rel string, data []byte) error {
	p, err := s.abs(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
