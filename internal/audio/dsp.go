package audio

import (
	"encoding/binary"
	"math"
)

// PCM16Bytes is little-endian signed 16-bit PCM (the protocol's pcm16 payload).
func PCM16Bytes(samples []float32) []byte {
	out := make([]byte, 2*len(samples))
	for i, v := range PCM16(samples) {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v)) //nolint:gosec // two's complement bits
	}
	return out
}

// Peak is the largest absolute finite sample value.
func Peak(s []float32) float64 {
	var p float64
	for _, v := range s {
		if a := math.Abs(float64(v)); a > p && !math.IsInf(a, 0) {
			p = a
		}
	}
	return p
}

// NonFinite counts NaN and infinite samples (a broken model output).
func NonFinite(s []float32) int {
	n := 0
	for _, v := range s {
		if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
			n++
		}
	}
	return n
}

// Normalize scales s in place so its peak reaches targetDB (dBFS, e.g. -1),
// boosting by at most maxGainDB. With maxGainDB = 0 it only attenuates audio
// that would clip, so sentences keep the model's own loudness (like the
// phone). It returns the gain applied, in dB.
func Normalize(s []float32, targetDB, maxGainDB float64) float64 {
	peak := Peak(s)
	if peak == 0 {
		return 0
	}
	gain := math.Pow(10, targetDB/20) / peak
	gain = math.Min(gain, math.Pow(10, maxGainDB/20))
	if gain == 1 || (gain > 1 && maxGainDB <= 0) {
		return 0
	}
	for i := range s {
		s[i] = float32(float64(s[i]) * gain)
	}
	return 20 * math.Log10(gain)
}

// resampleZeros is the number of sinc zero crossings on each side of the
// filter: 16 gives > 60 dB alias rejection, plenty for speech.
const resampleZeros = 16

// Resample converts s from one sample rate to another with a
// Blackman-windowed sinc filter (band-limited to the lower Nyquist rate).
// Rates outside 8 kHz..384 kHz return an unchanged copy.
func Resample(s []float32, from, to int) []float32 {
	if from == to || len(s) == 0 || from < minRate || from > maxRate || to < minRate || to > maxRate {
		return append([]float32(nil), s...)
	}
	ratio := float64(to) / float64(from)
	n := int(math.Round(float64(len(s)) * ratio))
	cutoff := math.Min(1, ratio) * 0.95 // fraction of the input Nyquist
	width := resampleZeros / cutoff     // filter half-width in input samples
	out := make([]float32, n)
	for i := range out {
		t := float64(i) / ratio // position in the input
		lo := max(int(math.Ceil(t-width)), 0)
		hi := min(int(math.Floor(t+width)), len(s)-1)
		var sum float64
		for j := lo; j <= hi; j++ {
			x := t - float64(j)
			sum += float64(s[j]) * cutoff * sinc(cutoff*x) * blackman(x/width)
		}
		out[i] = float32(sum)
	}
	return out
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// blackman is the Blackman window on [-1, 1].
func blackman(x float64) float64 {
	if x <= -1 || x >= 1 {
		return 0
	}
	p := math.Pi * (x + 1) // 0..2π
	return 0.42 - 0.5*math.Cos(p) + 0.08*math.Cos(2*p)
}
