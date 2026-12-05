// Package audio holds the PCM plumbing of the podcast: trimming and levelling
// TTS chunks, joining them with silence, and encoding the result to MP3.
//
// All samples are mono signed 16-bit. dBFS is relative to 32768 (a full-scale
// square wave is 0 dBFS). The constants below were measured on the in-cluster
// Qwen3-TTS voices (r3-mechanics in the design notes); they are not generic
// audio defaults.
package audio

import (
	"math"
	"time"
)

// Measured trim parameters. Raw chunks carry ~430 ms of leading and ~415 ms of
// trailing near-silence (up to 1.17 s). The floor is -70..-80 dBFS for clean
// voices but ~-55 dBFS for breathy ones (ryan), so the threshold sits at -45:
// low enough to keep soft word endings, high enough that a breath does not
// count as speech. Three consecutive 10 ms windows skip isolated breaths and
// ticks. 100 ms after the offset covers the p90 decay tail; the 5 ms
// raised-cosine fades stop the cuts from clicking.
const (
	trimWindowMs      = 10
	trimThresholdDBFS = -45.0
	trimRunWindows    = 3
	trimLeadMs        = 40
	trimTailMs        = 100
	trimFadeMs        = 5
)

// Measured levelling targets. The TTS peak-to-loudness ratio has a median of
// 16.3 dB and a max of 24.2 dB, so at -22 dBFS RMS only ~1% of chunks need the
// peak cap (at -18 it would be 36%).
const (
	LevelTargetDBFS      = -22.0
	LevelPeakCeilingDBFS = -1.0
)

// TrimSilence cuts the leading and trailing silence of one TTS chunk and fades
// the cut edges. It returns a new slice (the input is not modified); when no
// speech is found — including empty or shorter-than-30 ms input — it returns an
// empty slice, which callers should treat as a failed render.
//
// The pauses between chunks are inserted by the renderer, so each chunk's own
// silence must go: left in, it doubles every gap (~0.85 s extra per chunk) and
// whisper hallucinates "Продолжение следует…" on the trailing part.
func TrimSilence(s []int16, sampleRate int) []int16 {
	on, off, ok := speechBounds(s, sampleRate)
	if !ok {
		return []int16{}
	}
	w := sampleRate * trimWindowMs / 1000
	start := max(0, on*w-sampleRate*trimLeadMs/1000)
	end := min(len(s), (off+1)*w+sampleRate*trimTailMs/1000)

	out := make([]int16, end-start)
	copy(out, s[start:end])
	fadeEdges(out, sampleRate*trimFadeMs/1000)
	return out
}

// LongestSilence returns the longest run of silent 10 ms windows between the
// first and the last speech in s (edge silence is not counted). On normal
// trimmed chunks it never exceeded 1.71 s; a longer hole means the model
// stalled mid-chunk, which the token count alone does not reveal.
func LongestSilence(s []int16, sampleRate int) time.Duration {
	on, off, ok := speechBounds(s, sampleRate)
	if !ok {
		return 0
	}
	w := sampleRate * trimWindowMs / 1000
	thr := windowThreshold(w)
	best, run := 0, 0
	for i := on; i <= off; i++ {
		if windowEnergy(s[i*w:(i+1)*w]) > thr {
			run = 0
			continue
		}
		run++
		best = max(best, run)
	}
	return time.Duration(best*trimWindowMs) * time.Millisecond
}

// speechBounds finds the first and last 10 ms window of speech: the start of
// the first run of trimRunWindows loud windows, and the end of the last one.
func speechBounds(s []int16, sampleRate int) (on, off int, ok bool) {
	w := sampleRate * trimWindowMs / 1000
	if w <= 0 {
		return 0, 0, false
	}
	n := len(s) / w // a trailing partial window is ignored
	if n < trimRunWindows {
		return 0, 0, false
	}
	thr := windowThreshold(w)
	loud := make([]bool, n)
	for i := range n {
		loud[i] = windowEnergy(s[i*w:(i+1)*w]) > thr
	}

	on = -1
	for i, run := 0, 0; i < n; i++ {
		if !loud[i] {
			run = 0
			continue
		}
		if run++; run == trimRunWindows {
			on = i - trimRunWindows + 1
			break
		}
	}
	if on < 0 {
		return 0, 0, false
	}
	off = on + trimRunWindows - 1 // a run exists, so the backward scan finds one
	for i, run := n-1, 0; i >= 0; i-- {
		if !loud[i] {
			run = 0
			continue
		}
		if run++; run == trimRunWindows {
			off = i + trimRunWindows - 1
			break
		}
	}
	return on, off, true
}

// windowThreshold is the trim threshold as a sum of squares over w samples, so
// the per-window test needs no logarithm.
func windowThreshold(w int) float64 {
	amp := 32768 * math.Pow(10, trimThresholdDBFS/20)
	return amp * amp * float64(w)
}

func windowEnergy(win []int16) float64 {
	var sum float64
	for _, v := range win {
		f := float64(v)
		sum += f * f
	}
	return sum
}

// fadeEdges applies an n-sample raised-cosine fade-in and fade-out in place.
func fadeEdges(s []int16, n int) {
	n = min(n, len(s)/2)
	if n <= 0 {
		return
	}
	for i := range n {
		g := 0.0 // a 1-sample fade just zeroes the edge sample
		if n > 1 {
			g = 0.5 - 0.5*math.Cos(math.Pi*float64(i)/float64(n-1))
		}
		s[i] = clip16(float64(s[i]) * g)
		j := len(s) - 1 - i
		s[j] = clip16(float64(s[j]) * g)
	}
}

// Level scales speech so its RMS hits targetDBFS, never letting the sample
// peak exceed peakCeilingDBFS, and returns a new slice.
//
// Voices differ by up to 12.4 LU on identical text and one voice's chunks
// spread 7–13 LU; the final loudnorm alone leaves 6–13 LU jumps between
// chunks, levelling each chunk first brings that to 1–2 LU. Plain RMS of a
// trimmed chunk tracks EBU R128 loudness within 0.36 dB (SD), so no K-weighting.
// Silent input is returned unchanged.
func Level(s []int16, targetDBFS, peakCeilingDBFS float64) []int16 {
	out := make([]int16, len(s))
	if len(s) == 0 {
		return out
	}
	var sumSq, peak float64
	for _, v := range s {
		f := float64(v)
		sumSq += f * f
		peak = max(peak, math.Abs(f))
	}
	if sumSq == 0 {
		copy(out, s)
		return out
	}
	rms := math.Sqrt(sumSq / float64(len(s)))
	gain := math.Pow(10, (targetDBFS-20*math.Log10(rms/32768))/20)
	gain = min(gain, math.Pow(10, peakCeilingDBFS/20)*32768/peak)
	for i, v := range s {
		out[i] = clip16(float64(v) * gain)
	}
	return out
}

// Silence returns ms milliseconds of digital silence. Pauses between chunks are
// pure zeros: the chunks are trimmed and faded, so there is no room tone to
// match.
func Silence(sampleRate, ms int) []int16 {
	return make([]int16, max(0, sampleRate*ms/1000))
}

// Duration converts a sample count to playing time.
func Duration(n, sampleRate int) time.Duration {
	if sampleRate <= 0 || n <= 0 {
		return 0
	}
	return time.Duration(int64(n) * int64(time.Second) / int64(sampleRate))
}

func clip16(f float64) int16 {
	f = math.Round(f)
	switch {
	case f > math.MaxInt16:
		return math.MaxInt16
	case f < math.MinInt16:
		return math.MinInt16
	}
	return int16(f)
}
