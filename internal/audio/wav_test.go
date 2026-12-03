package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestPCM16Clamps(t *testing.T) {
	got := PCM16([]float32{0, 1, -1, 2, -2, 0.5})
	want := []int16{0, 32767, -32767, 32767, -32768, 16384}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%d: got %d want %d", i, got[i], want[i])
		}
	}
}

func TestWAVRoundTrip(t *testing.T) {
	in := make([]float32, 2400)
	for i := range in {
		in[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/24000))
	}
	var buf bytes.Buffer
	if err := WriteWAV(&buf, in, 24000); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 44+len(in)*2 {
		t.Fatalf("size %d", buf.Len())
	}
	out, rate, err := ReadWAV(&buf)
	if err != nil || rate != 24000 || len(out) != len(in) {
		t.Fatalf("rate %d len %d err %v", rate, len(out), err)
	}
	for i := range in {
		if math.Abs(float64(in[i]-out[i])) > 1.0/16384 {
			t.Fatalf("sample %d: %v vs %v", i, in[i], out[i])
		}
	}
}

// ffmpeg writes a LIST chunk and may write stereo; both must be handled.
func TestReadWAVSkipsChunksAndMixesStereo(t *testing.T) {
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	pcm := []int16{1000, 3000, -2000, -4000}
	w([]byte("RIFF"))
	w(uint32(0))
	w([]byte("WAVE"))
	w([]byte("LIST"))
	w(uint32(3))
	w([]byte{1, 2, 3, 0}) // odd size + pad byte
	w([]byte("fmt "))
	w(uint32(16))
	w([]uint16{1, 2})
	w([]uint32{16000, 64000})
	w([]uint16{4, 16})
	w([]byte("data"))
	w(uint32(len(pcm) * 2))
	w(pcm)
	out, rate, err := ReadWAV(&b)
	if err != nil || rate != 16000 || len(out) != 2 {
		t.Fatalf("rate %d len %d err %v", rate, len(out), err)
	}
	if out[0] != 2000.0/32768 || out[1] != -3000.0/32768 {
		t.Fatalf("mix %v", out)
	}
}

func TestReadWAVRejectsGarbage(t *testing.T) {
	if _, _, err := ReadWAV(bytes.NewReader([]byte("not a wav file at all, nope"))); err == nil {
		t.Fatal("garbage accepted")
	}
}
