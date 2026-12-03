package audio

import (
	"fmt"
	"math"
)

// Parity compares two renderings of the same sentence (for example the
// server's WAV and the phone's AAC file decoded to WAV). Sample-exact
// comparison is impossible (AAC is lossy, encoders add delay, onnxruntime on
// ARM and x86 differ slightly, VITS adds noise), so it compares loudness
// envelopes: RMS in 20 ms frames, each signal normalized to its own level,
// aligned by the best lag, and reports the RMS of their difference.
type Parity struct {
	DurationRatio float64 // len(a)/len(b) in seconds
	LevelDB       float64 // overall RMS of a relative to b
	LagMs         int     // shift of a that aligns it best with b
	EnvResidual   float64 // RMS(envA-envB)/RMS(envB) after alignment; 0 = identical
}

// Thresholds decide whether a Parity passes.
type Thresholds struct {
	MaxDurationDiff float64 // |DurationRatio-1|
	MaxLevelDB      float64 // |LevelDB|
	MaxEnvResidual  float64
}

// Check returns an error describing every metric over its threshold.
func (p Parity) Check(t Thresholds) error {
	var bad []string
	if d := math.Abs(p.DurationRatio - 1); d > t.MaxDurationDiff {
		bad = append(bad, fmt.Sprintf("duration off by %.1f%% (max %.1f%%)", d*100, t.MaxDurationDiff*100))
	}
	if math.Abs(p.LevelDB) > t.MaxLevelDB {
		bad = append(bad, fmt.Sprintf("level off by %.1f dB (max %.1f)", p.LevelDB, t.MaxLevelDB))
	}
	if p.EnvResidual > t.MaxEnvResidual {
		bad = append(bad, fmt.Sprintf("envelope residual %.3f (max %.3f)", p.EnvResidual, t.MaxEnvResidual))
	}
	if len(bad) > 0 {
		return fmt.Errorf("parity: %v", bad)
	}
	return nil
}

func (p Parity) String() string {
	return fmt.Sprintf("duration x%.3f, level %+.2f dB, lag %d ms, envelope residual %.3f",
		p.DurationRatio, p.LevelDB, p.LagMs, p.EnvResidual)
}

const (
	frameMs = 20
	maxLag  = 15 // frames (300 ms): AAC priming and leading silence differ
)

// Compare computes the parity metrics of a against reference b.
func Compare(a []float32, rateA int, b []float32, rateB int) Parity {
	p := Parity{LevelDB: math.Inf(-1)}
	// Below minRate a 20 ms frame could be empty (and loop forever).
	if rateA < minRate || rateB < minRate || len(a) == 0 || len(b) == 0 {
		return Parity{EnvResidual: math.Inf(1), LevelDB: math.Inf(-1)}
	}
	p.DurationRatio = (float64(len(a)) / float64(rateA)) / (float64(len(b)) / float64(rateB))
	ra, rb := rms(a), rms(b)
	if ra > 0 && rb > 0 {
		p.LevelDB = 20 * math.Log10(ra/rb)
	}
	ea, eb := envelope(a, rateA), envelope(b, rateB)
	best, bestLag := math.Inf(1), 0
	for lag := -maxLag; lag <= maxLag; lag++ {
		if r := residual(ea, eb, lag); r < best {
			best, bestLag = r, lag
		}
	}
	p.EnvResidual, p.LagMs = best, bestLag*frameMs
	return p
}

func rms(s []float32) float64 {
	var sum float64
	for _, v := range s {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(s)))
}

// envelope returns per-frame RMS divided by the signal's overall RMS.
func envelope(s []float32, rate int) []float64 {
	n := rate * frameMs / 1000
	out := make([]float64, 0, len(s)/n+1)
	for i := 0; i < len(s); i += n {
		out = append(out, rms(s[i:min(i+n, len(s))]))
	}
	total := rms(s)
	if total > 0 {
		for i := range out {
			out[i] /= total
		}
	}
	return out
}

// residual compares a shifted by lag frames with b over b's whole length;
// frames missing on either side count as silence, so length differences
// are penalized.
func residual(a, b []float64, lag int) float64 {
	n := max(len(b), len(a)-lag)
	var diff, ref float64
	for i := range n {
		var x, y float64
		if j := i + lag; j >= 0 && j < len(a) {
			x = a[j]
		}
		if i < len(b) {
			y = b[i]
		}
		diff += (x - y) * (x - y)
		ref += y * y
	}
	if ref == 0 {
		return math.Inf(1)
	}
	return math.Sqrt(diff / ref)
}
