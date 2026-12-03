package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func sine(freq float64, rate, n int, amp float64) []float32 {
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(amp * math.Sin(2*math.Pi*freq*float64(i)/float64(rate)))
	}
	return s
}

// level is the amplitude of freq in s (Goertzel), skipping the edges.
func level(s []float32, rate int, freq float64) float64 {
	edge := len(s) / 10
	s = s[edge : len(s)-edge]
	w := 2 * math.Pi * freq / float64(rate)
	var re, im float64
	for i, v := range s {
		re += float64(v) * math.Cos(w*float64(i))
		im -= float64(v) * math.Sin(w*float64(i))
	}
	return 2 * math.Hypot(re, im) / float64(len(s))
}

func TestPCM16Bytes(t *testing.T) {
	b := PCM16Bytes([]float32{0, 1, -1, 0.5})
	want := []int16{0, 32767, -32767, 16384}
	for i, w := range want {
		if got := int16(binary.LittleEndian.Uint16(b[2*i:])); got != w { //nolint:gosec // test
			t.Fatalf("%d: %d want %d", i, got, w)
		}
	}
}

func TestResampleKeepsToneAndLength(t *testing.T) {
	for _, tc := range []struct{ from, to int }{{24000, 22050}, {22050, 24000}, {24000, 16000}, {16000, 48000}} {
		in := sine(440, tc.from, tc.from, 0.5) // 1 s
		out := Resample(in, tc.from, tc.to)
		if len(out) != tc.to {
			t.Fatalf("%d->%d: %d samples", tc.from, tc.to, len(out))
		}
		if a := level(out, tc.to, 440); math.Abs(a-0.5) > 0.01 {
			t.Errorf("%d->%d: 440 Hz amplitude %.4f, want 0.5", tc.from, tc.to, a)
		}
		if a := level(out, tc.to, 1000); a > 0.005 {
			t.Errorf("%d->%d: spurious 1 kHz %.4f", tc.from, tc.to, a)
		}
	}
}

func TestResampleRejectsAliases(t *testing.T) {
	// 10 kHz is above the 8 kHz Nyquist of 16 kHz: it must be filtered out,
	// not folded back to 6 kHz.
	out := Resample(sine(10000, 24000, 24000, 0.5), 24000, 16000)
	if a := level(out, 16000, 6000); a > 0.5*math.Pow(10, -50.0/20) {
		t.Fatalf("alias at 6 kHz: %.5f (> -50 dB)", a)
	}
	if got := Resample([]float32{1, 2}, 24000, 24000); len(got) != 2 || got[1] != 2 {
		t.Fatal("same rate must copy")
	}
}

func TestNormalize(t *testing.T) {
	loud := sine(440, 24000, 2400, 1.4) // clips
	if g := Normalize(loud, -1, 0); math.Abs(Peak(loud)-math.Pow(10, -1.0/20)) > 1e-3 || g >= 0 {
		t.Fatalf("clip limit: peak %.4f gain %.2f", Peak(loud), g)
	}
	quiet := sine(440, 24000, 2400, 0.1)
	if g := Normalize(quiet, -1, 0); g != 0 || math.Abs(Peak(quiet)-0.1) > 1e-6 {
		t.Fatalf("boost with maxGain 0: gain %.2f", g)
	}
	if g := Normalize(quiet, -1, 6); math.Abs(g-6) > 1e-9 || math.Abs(Peak(quiet)-0.1*math.Pow(10, 6.0/20)) > 1e-3 {
		t.Fatalf("boost capped at 6 dB: gain %.2f peak %.4f", g, Peak(quiet))
	}
	silent := make([]float32, 10)
	if Normalize(silent, -1, 20) != 0 {
		t.Fatal("silence boosted")
	}
}

func TestNonFiniteAndBounds(t *testing.T) {
	s := []float32{0.5, float32(math.NaN()), float32(math.Inf(1)), -0.25}
	if NonFinite(s) != 2 || Peak(s) != 0.5 {
		t.Fatalf("nonfinite %d peak %v", NonFinite(s), Peak(s))
	}
	if got := Resample([]float32{1, 2, 3}, 1, 1_000_000_000); len(got) != 3 {
		t.Fatalf("absurd rate resampled to %d samples", len(got))
	}
}
