package audio

import (
	"math"
	"math/rand/v2"
	"testing"
)

// pitchSignalOf renders sec seconds of a tone whose frequency at time t is
// f(t), with the given harmonics' amplitudes (1st = the fundamental), at
// peak dBFS.
func pitchSignalOf(rate int, sec float64, f func(t float64) float64, harmonics []float64, dbfs float64) []int16 {
	n := int(sec * float64(rate))
	out := make([]int16, n)
	var sum float64
	for _, a := range harmonics {
		sum += math.Abs(a)
	}
	gain := 32767 * math.Pow(10, dbfs/20) / sum
	phase := 0.0
	for i := range out {
		t := float64(i) / float64(rate)
		phase += 2 * math.Pi * f(t) / float64(rate)
		var v float64
		for k, a := range harmonics {
			v += a * math.Sin(float64(k+1)*phase)
		}
		out[i] = clip16(v * gain)
	}
	return out
}

func constHz(hz float64) func(float64) float64 { return func(float64) float64 { return hz } }

func TestMedianPitchTones(t *testing.T) {
	voice := []float64{1, 0.6, 0.4, 0.3, 0.2, 0.15} // a buzzy, voice-like spectrum
	cases := []struct {
		name      string
		rate      int
		pcm       []int16
		want, tol float64
	}{
		{"sine 120 Hz", 24000, pitchSignalOf(24000, 1, constHz(120), []float64{1}, -12), 120, 1},
		{"sine 210 Hz", 24000, pitchSignalOf(24000, 1, constHz(210), []float64{1}, -12), 210, 1.5},
		{"harmonics 150 Hz", 24000, pitchSignalOf(24000, 1, constHz(150), voice, -12), 150, 1.5},
		{"harmonics 280 Hz", 24000, pitchSignalOf(24000, 1, constHz(280), voice, -12), 280, 2.5},
		// A missing fundamental is still the period the ear hears.
		{"no fundamental 140 Hz", 24000, pitchSignalOf(24000, 1, constHz(140), []float64{0, 1, 0.8, 0.6}, -12), 140, 1.5},
		{"16 kHz input", 16000, pitchSignalOf(16000, 1, constHz(180), voice, -12), 180, 2},
		// A glide 100→200 Hz spends half its time under 150 Hz.
		{"glide", 24000, pitchSignalOf(24000, 2, func(t float64) float64 { return 100 + 50*t }, voice, -12), 150, 3},
		{"near the floor", 24000, pitchSignalOf(24000, 1, constHz(70), voice, -12), 70, 1},
		{"near the ceiling", 24000, pitchSignalOf(24000, 1, constHz(450), []float64{1}, -12), 450, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hz, voiced := MedianPitch(tc.pcm, tc.rate)
			if math.Abs(hz-tc.want) > tc.tol {
				t.Errorf("median %.2f Hz, want %.0f ± %.1f", hz, tc.want, tc.tol)
			}
			// 10 ms frames, all but the last window's worth voiced.
			frames := len(tc.pcm) * 100 / tc.rate
			if voiced < frames*8/10 || voiced > frames {
				t.Errorf("%d voiced frames of %d", voiced, frames)
			}
		})
	}
}

// The median follows the bulk of a take, not its excursions: an
// exclamation an octave up for a fifth of the take leaves it where it was.
func TestMedianPitchIsTheBulk(t *testing.T) {
	voice := []float64{1, 0.6, 0.4, 0.3}
	pcm := append(pitchSignalOf(24000, 2, constHz(140), voice, -12), pitchSignalOf(24000, 0.5, constHz(280), voice, -12)...)
	if hz, _ := MedianPitch(pcm, 24000); math.Abs(hz-140) > 2 {
		t.Errorf("median %.1f Hz, want 140", hz)
	}
}

func TestMedianPitchUnvoiced(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	noise := make([]int16, 24000)
	for i := range noise {
		noise[i] = int16(r.NormFloat64() * 3000)
	}
	quiet := pitchSignalOf(24000, 1, constHz(150), []float64{1}, -60) // under the trim threshold
	cases := []struct {
		name string
		pcm  []int16
		rate int
	}{
		{"empty", nil, 24000},
		{"silence", make([]int16, 24000), 24000},
		{"too short for a window", pitchSignalOf(24000, 0.02, constHz(150), []float64{1}, -12), 24000},
		{"noise", noise, 24000},
		{"too quiet", quiet, 24000},
		{"no rate", pitchSignalOf(24000, 1, constHz(150), []float64{1}, -12), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hz, voiced := MedianPitch(tc.pcm, tc.rate)
			// White noise dips under the threshold now and then; a handful of
			// frames out of 100 would not make a median anyone relies on.
			if voiced > 5 || (voiced == 0 && hz != 0) {
				t.Errorf("median %.1f Hz from %d voiced frames, want none", hz, voiced)
			}
		})
	}
}
