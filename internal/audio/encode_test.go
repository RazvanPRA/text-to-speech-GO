package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
}

func TestEncodePCM16(t *testing.T) {
	in := sine(440, 22050, 22050/2, 0.5)
	e, err := Encoder{}.Encode(context.Background(), in, 22050, FormatPCM16)
	if err != nil {
		t.Fatal(err)
	}
	if e.DurationMs != 500 || e.SampleRate != 22050 || len(e.Data) != 2*len(in) || e.Format.Code() != 1 {
		t.Fatalf("%+v", e)
	}
	if v := int16(binary.LittleEndian.Uint16(e.Data[2:])); v != PCM16(in)[1] { //nolint:gosec // test
		t.Fatalf("sample 1: %d", v)
	}
}

func TestEncodeAACLikeThePhone(t *testing.T) {
	needFFmpeg(t)
	in := sine(440, 24000, 48000, 0.5) // 2 s
	e, err := Encoder{}.Encode(context.Background(), in, 24000, FormatAAC)
	if err != nil {
		t.Fatal(err)
	}
	if e.DurationMs != 2000 || e.Format.Code() != 2 {
		t.Fatalf("%+v", e)
	}
	// An MP4 file starting with ftyp, small (~48 kbit/s), and no metadata.
	if len(e.Data) < 12 || string(e.Data[4:8]) != "ftyp" {
		t.Fatalf("not an MP4: % x", e.Data[:min(12, len(e.Data))])
	}
	if kb := len(e.Data) * 8 / 2 / 1000; kb < 30 || kb > 70 {
		t.Fatalf("bitrate ~%d kbit/s", kb)
	}
	if bytes.Contains(e.Data, []byte("Lavf")) {
		t.Fatal("encoder metadata written")
	}
	p := filepath.Join(t.TempDir(), "a.m4a")
	if err := os.WriteFile(p, e.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
		"stream=codec_name,profile,channels,sample_rate", "-of", "default=nw=1", p).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"codec_name=aac", "profile=LC", "channels=1", "sample_rate=24000"} {
		if !strings.Contains(string(probe), want) {
			t.Errorf("ffprobe: missing %s in\n%s", want, probe)
		}
	}
	// Decode back: the tone survives and the length is right (plus priming).
	dec := filepath.Join(t.TempDir(), "d.wav")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-i", p, "-c:a", "pcm_s16le", dec).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	f, err := os.Open(dec) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out, rate, err := ReadWAV(f)
	if err != nil {
		t.Fatal(err)
	}
	if rate != 24000 || math.Abs(float64(len(out)-len(in))) > 4096 {
		t.Fatalf("decoded %d samples at %d Hz, want ~%d", len(out), rate, len(in))
	}
	if a := level(out, rate, 440); math.Abs(a-0.5) > 0.05 {
		t.Fatalf("440 Hz amplitude after AAC %.3f", a)
	}
}

func TestEncodeErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := (Encoder{}).Encode(ctx, nil, 24000, FormatPCM16); err == nil {
		t.Fatal("empty audio accepted")
	}
	if _, err := (Encoder{}).Encode(ctx, []float32{0}, 24000, "mp3"); err == nil {
		t.Fatal("mp3 accepted")
	}
	missing := Encoder{FFmpeg: ""}
	t.Setenv("PATH", t.TempDir())
	if err := missing.Check(FormatAAC); !errors.Is(err, ErrNoFFmpeg) {
		t.Fatalf("got %v", err)
	}
	if err := missing.Check(FormatPCM16); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFormat("wav"); err == nil {
		t.Fatal("wav accepted")
	}
}

func TestEncodeAACHonoursContext(t *testing.T) {
	needFFmpeg(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (Encoder{}).Encode(ctx, sine(440, 24000, 24000, 0.5), 24000, FormatAAC); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestEncodeRefusesNonFinite(t *testing.T) {
	s := sine(440, 24000, 2400, 0.5)
	s[10] = float32(math.NaN())
	if _, err := (Encoder{}).Encode(context.Background(), s, 24000, FormatPCM16); err == nil {
		t.Fatal("NaN audio encoded")
	}
}
