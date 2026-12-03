package audio

import (
	"math"
	"math/rand/v2"
	"testing"
)

// speechLike is a 220 Hz tone gated into syllables (deterministic).
func speechLike(rate int, ms int, seed uint64) []float32 { return syllables(rate, ms, seed, 180) }

func syllables(rate, ms int, seed uint64, sylMs int) []float32 {
	r := rand.New(rand.NewPCG(seed, 1))
	n := rate * ms / 1000
	out := make([]float32, n)
	syl := rate * sylMs / 1000
	for i := range out {
		gate := 0.0
		if (i/syl)%3 != 2 {
			gate = 0.5 + 0.5*math.Sin(math.Pi*float64(i%syl)/float64(syl))
		}
		out[i] = float32(0.4*gate*math.Sin(2*math.Pi*220*float64(i)/float64(rate)) + 0.002*r.NormFloat64())
	}
	return out
}

var strict = Thresholds{MaxDurationDiff: 0.05, MaxLevelDB: 2, MaxEnvResidual: 0.25}

func TestIdenticalSignalsMatch(t *testing.T) {
	a := speechLike(24000, 2000, 1)
	p := Compare(a, 24000, a, 24000)
	if p.EnvResidual > 1e-9 || p.LagMs != 0 || math.Abs(p.LevelDB) > 1e-9 || p.DurationRatio != 1 {
		t.Fatalf("%v", p)
	}
}

func TestDelayGainAndRateDoNotMatter(t *testing.T) {
	ref := speechLike(24000, 2000, 1)
	// 60 ms of leading silence (like AAC priming), -1 dB, other noise.
	got := append(make([]float32, 24000*60/1000), speechLike(24000, 2000, 2)...)
	for i := range got {
		got[i] *= 0.89
	}
	p := Compare(got, 24000, ref, 24000)
	if err := p.Check(strict); err != nil {
		t.Fatalf("%v: %v", p, err)
	}
	if p.LagMs != 60 {
		t.Fatalf("lag %d", p.LagMs)
	}
	half := speechLike(12000, 2000, 1)
	if err := Compare(half, 12000, ref, 24000).Check(strict); err != nil {
		t.Fatalf("rate: %v", err)
	}
}

func TestDifferentSignalsFail(t *testing.T) {
	ref := speechLike(24000, 2000, 1)
	longer := speechLike(24000, 2600, 1)
	if Compare(longer, 24000, ref, 24000).Check(strict) == nil {
		t.Fatal("30% longer audio passed")
	}
	// A different rhythm (another sentence): 130 ms syllables.
	if p := Compare(syllables(24000, 2000, 1, 130), 24000, ref, 24000); p.Check(strict) == nil {
		t.Fatalf("different envelope passed: %v", p)
	}
	if p := Compare(make([]float32, 100), 24000, ref, 24000); p.Check(strict) == nil {
		t.Fatalf("silence passed: %v", p)
	}
}

func TestCompareRejectsTinyRates(t *testing.T) {
	p := Compare([]float32{1, 2, 3}, 8, []float32{1, 2, 3}, 8)
	if p.Check(strict) == nil {
		t.Fatalf("tiny rate passed: %v", p)
	}
}
