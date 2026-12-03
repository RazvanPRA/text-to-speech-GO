package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// Format is an audio encoding the phone accepts (protocol: format u8).
type Format string

// Formats, in the server's order of preference.
const (
	FormatAAC   Format = "aac"   // AAC-LC mono in an .m4a (MP4) file; frame code 2
	FormatPCM16 Format = "pcm16" // raw little-endian s16 mono; frame code 1
)

// Code is the ABK2 frame's format byte.
func (f Format) Code() uint8 {
	switch f {
	case FormatPCM16:
		return 1
	case FormatAAC:
		return 2
	}
	return 0
}

// ParseFormat accepts "aac" or "pcm16".
func ParseFormat(s string) (Format, error) {
	switch f := Format(s); f {
	case FormatAAC, FormatPCM16:
		return f, nil
	}
	return "", fmt.Errorf("unknown audio format %q (aac | pcm16)", s)
}

// Encoded is one sentence ready to send.
type Encoded struct {
	Format     Format
	Data       []byte
	SampleRate int
	DurationMs int // of the PCM, before encoding: the phone's file name uses it
}

// Encoder turns PCM into a wire format. AAC uses ffmpeg, encoding like the
// phone's AacCodec: AAC-LC, mono, 48 kbit/s, at the model's sample rate.
type Encoder struct {
	FFmpeg     string // path to ffmpeg; "" looks it up in PATH
	AACBitrate int    // bit/s; 0 = 48000 (the phone's BIT_RATE)
	TempDir    string // where ffmpeg writes; "" = the OS temp dir. The server uses the
	// audio volume, where purge sweeps .tmp-* left by a crash.
}

// ErrNoFFmpeg means AAC is unavailable on this machine.
var ErrNoFFmpeg = errors.New("ffmpeg not found (needed for aac)")

func (e Encoder) ffmpeg() (string, error) {
	if e.FFmpeg != "" {
		return e.FFmpeg, nil
	}
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", ErrNoFFmpeg
	}
	return p, nil
}

// Check reports whether f can be encoded here.
func (e Encoder) Check(f Format) error {
	if f == FormatAAC {
		_, err := e.ffmpeg()
		return err
	}
	_, err := ParseFormat(string(f))
	return err
}

// Encode converts mono float32 PCM to f.
func (e Encoder) Encode(ctx context.Context, samples []float32, rate int, f Format) (Encoded, error) {
	if len(samples) == 0 || rate < minRate || rate > maxRate {
		return Encoded{}, errors.New("encode: empty audio or bad sample rate")
	}
	if n := NonFinite(samples); n > 0 {
		return Encoded{}, fmt.Errorf("encode: %d NaN or infinite samples (broken model output)", n)
	}
	out := Encoded{Format: f, SampleRate: rate, DurationMs: len(samples) * 1000 / rate}
	switch f {
	case FormatPCM16:
		out.Data = PCM16Bytes(samples)
	case FormatAAC:
		data, err := e.aac(ctx, samples, rate)
		if err != nil {
			return Encoded{}, err
		}
		out.Data = data
	default:
		return Encoded{}, fmt.Errorf("unknown audio format %q", f)
	}
	return out, nil
}

// aac pipes PCM into ffmpeg and returns an .m4a. MP4 needs a seekable output
// for its index (moov), so ffmpeg writes a temporary file.
func (e Encoder) aac(ctx context.Context, samples []float32, rate int) ([]byte, error) {
	bin, err := e.ffmpeg()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(e.TempDir, ".tmp-aac-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "a.m4a")
	bitrate := e.AACBitrate
	if bitrate <= 0 {
		bitrate = 48000
	}
	cmd := exec.CommandContext(ctx, bin, //nolint:gosec // fixed arguments, binary from config/PATH
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "1", "-i", "pipe:0",
		"-c:a", "aac", "-profile:a", "aac_low", "-b:a", strconv.Itoa(bitrate), "-ac", "1",
		"-map_metadata", "-1", "-fflags", "+bitexact", "-flags:a", "+bitexact",
		"-movflags", "+faststart", "-f", "ipod", "-y", file)
	cmd.Stdin = bytes.NewReader(PCM16Bytes(samples))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// ffmpeg's stderr describes the stream, never the sentence text.
		return nil, fmt.Errorf("aac encode: %w: %s", err, firstLine(stderr.String()))
	}
	return os.ReadFile(file) //nolint:gosec // our own temp file
}

func firstLine(s string) string {
	if i := bytes.IndexByte([]byte(s), '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
