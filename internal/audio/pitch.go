package audio

import (
	"math"
	"slices"
)

// Pitch tracking for the renderer's voice check: a cloned voice now and then
// drifts into a much higher register for a whole take, which neither the token
// count nor whisper notices. The tracker is YIN (de Cheveigné & Kawahara 2002)
// on a 1 kHz low-passed copy decimated to ~8 kHz: 40 ms windows every 10 ms,
// 60–500 Hz, a frame voiced when its normalised difference dips under
// yinThreshold and it is louder than the trim threshold. The median over the
// voiced frames shrugs off the odd octave error.
const (
	pitchAnalysisHz = 8000
	pitchMinHz      = 60.0
	pitchMaxHz      = 500.0
	pitchHopMs      = 10
	pitchWindowMs   = 40
	pitchLowPassHz  = 1000.0
	yinThreshold    = 0.15
)

// MedianPitch returns the median fundamental frequency of the voiced 10 ms
// frames of pcm, and how many frames were voiced. With no voiced frame the
// median is 0.
func MedianPitch(pcm []int16, sampleRate int) (hz float64, voiced int) {
	x, rate := pitchSignal(pcm, sampleRate)
	if rate <= 0 {
		return 0, 0
	}
	win := rate * pitchWindowMs / 1000
	hop := rate * pitchHopMs / 1000
	tauMin := int(math.Floor(float64(rate) / pitchMaxHz))
	tauMax := int(math.Ceil(float64(rate) / pitchMinHz))
	if win <= 0 || hop <= 0 || tauMin < 2 {
		return 0, 0
	}
	gate := 32768 * math.Pow(10, trimThresholdDBFS/20)
	gate *= gate * float64(win) // as a sum of squares over the window

	d := make([]float64, tauMax+2)
	var f0s []float64
	for t := 0; t+win+tauMax+1 <= len(x); t += hop {
		var energy float64
		for _, v := range x[t : t+win] {
			energy += v * v
		}
		if energy < gate {
			continue
		}
		if p, ok := yinFrame(x[t:t+win+tauMax+1], win, tauMin, tauMax, d); ok {
			f0s = append(f0s, float64(rate)/p)
		}
	}
	if len(f0s) == 0 {
		return 0, 0
	}
	slices.Sort(f0s)
	n := len(f0s)
	if n%2 == 1 {
		return f0s[n/2], n
	}
	return (f0s[n/2-1] + f0s[n/2]) / 2, n
}

// yinFrame returns the period in samples of one frame (x holds the window and
// tauMax+1 samples after it), or false when the frame is not voiced. d is
// scratch space of at least tauMax+2 values.
func yinFrame(x []float64, win, tauMin, tauMax int, d []float64) (float64, bool) {
	// Cumulative-mean-normalised difference function, d[0] = 1.
	d[0] = 1
	var sum float64
	for tau := 1; tau <= tauMax+1; tau++ {
		var s float64
		for j := range win {
			v := x[j] - x[j+tau]
			s += v * v
		}
		sum += s
		if sum == 0 {
			d[tau] = 1
			continue
		}
		d[tau] = s * float64(tau) / sum
	}
	// The first dip under the threshold, followed down to its minimum.
	for tau := tauMin; tau <= tauMax; tau++ {
		if d[tau] >= yinThreshold {
			continue
		}
		for tau < tauMax && d[tau+1] < d[tau] {
			tau++
		}
		// Parabolic interpolation around the minimum.
		a, b, c := d[tau-1], d[tau], d[tau+1]
		p := float64(tau)
		if den := a - 2*b + c; den > 0 {
			p += (a - c) / (2 * den)
		}
		return p, true
	}
	return 0, false
}

// pitchSignal low-passes pcm at pitchLowPassHz (a 4th-order Butterworth, two
// biquads) and decimates it to about pitchAnalysisHz, returning the samples as
// floats and their rate.
func pitchSignal(pcm []int16, sampleRate int) ([]float64, int) {
	if sampleRate <= 0 || len(pcm) == 0 {
		return nil, 0
	}
	step := max(1, sampleRate/pitchAnalysisHz)
	rate := sampleRate / step
	lp := []*biquad{
		newLowPass(pitchLowPassHz, 0.54119610, sampleRate),
		newLowPass(pitchLowPassHz, 1.30656296, sampleRate),
	}
	out := make([]float64, 0, len(pcm)/step+1)
	for i, v := range pcm {
		y := float64(v)
		for _, f := range lp {
			y = f.next(y)
		}
		if i%step == 0 {
			out = append(out, y)
		}
	}
	return out, rate
}

// biquad is an RBJ-cookbook second-order section in direct form I.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func newLowPass(fc, q float64, sampleRate int) *biquad {
	w := 2 * math.Pi * fc / float64(sampleRate)
	alpha := math.Sin(w) / (2 * q)
	cos := math.Cos(w)
	a0 := 1 + alpha
	return &biquad{
		b0: (1 - cos) / 2 / a0,
		b1: (1 - cos) / a0,
		b2: (1 - cos) / 2 / a0,
		a1: -2 * cos / a0,
		a2: (1 - alpha) / a0,
	}
}

func (f *biquad) next(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1 = f.x1, x
	f.y2, f.y1 = f.y1, y
	return y
}
