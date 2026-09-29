package audio

import (
	"math"
	"slices"
	"testing"
	"time"
)

const sr = 24000

// tone returns ms milliseconds of a 220 Hz sine whose RMS is rmsDBFS.
func tone(ms int, rmsDBFS float64) []int16 {
	amp := 32768 * math.Pow(10, rmsDBFS/20) * math.Sqrt2
	n := sr * ms / 1000
	out := make([]int16, n)
	for i := range out {
		out[i] = clip16(amp * math.Sin(2*math.Pi*220*float64(i)/sr))
	}
	return out
}

func silence(ms int) []int16 { return make([]int16, sr*ms/1000) }

func concat(parts ...[]int16) []int16 { return slices.Concat(parts...) }

func ms(n int) time.Duration { return Duration(n, sr) }

func rmsDBFS(s []int16) float64 {
	var sum float64
	for _, v := range s {
		sum += float64(v) * float64(v)
	}
	return 20 * math.Log10(math.Sqrt(sum/float64(len(s)))/32768)
}

func peakAbs(s []int16) int {
	p := 0
	for _, v := range s {
		p = max(p, abs(int(v)))
	}
	return p
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func near(got, want, tol time.Duration) bool {
	d := got - want
	return d >= -tol && d <= tol
}

func TestTrimSilence(t *testing.T) {
	cases := []struct {
		name string
		in   []int16
		rate int
		want time.Duration // expected trimmed length; 0 = empty result
	}{
		{name: "nil", in: nil, rate: sr},
		{name: "empty", in: []int16{}, rate: sr},
		{name: "shorter than three windows", in: tone(25, -20), rate: sr},
		{name: "digital silence", in: silence(1000), rate: sr},
		{name: "noise floor below threshold", in: tone(1000, -55), rate: sr},
		{name: "invalid sample rate", in: tone(500, -20), rate: 0},
		{
			// 40 ms kept before the onset, 100 ms after the offset.
			name: "speech between silences",
			in:   concat(silence(500), tone(1000, -20), silence(400)),
			rate: sr,
			want: 1140 * time.Millisecond,
		},
		{
			// Margins are clamped to the buffer, never read out of range.
			name: "speech touching both edges",
			in:   tone(800, -20),
			rate: sr,
			want: 800 * time.Millisecond,
		},
		{
			// A 20 ms breath is two windows: below the three-window run, so
			// the onset stays at the real speech.
			name: "isolated breath ignored",
			in:   concat(silence(100), tone(20, -25), silence(380), tone(600, -20), silence(300)),
			rate: sr,
			want: 740 * time.Millisecond,
		},
		{
			// Internal pauses are kept: only the edges are cut.
			name: "internal pause kept",
			in:   concat(silence(300), tone(300, -20), silence(700), tone(300, -20), silence(300)),
			rate: sr,
			want: 1440 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(tc.in)
			got := TrimSilence(tc.in, tc.rate)
			if got == nil {
				t.Fatal("got nil, want a non-nil (possibly empty) slice")
			}
			if !slices.Equal(tc.in, orig) {
				t.Error("input was modified")
			}
			if tc.want == 0 {
				if len(got) != 0 {
					t.Fatalf("got %v of audio, want empty", ms(len(got)))
				}
				return
			}
			if !near(ms(len(got)), tc.want, 10*time.Millisecond) {
				t.Errorf("trimmed length %v, want %v ±10ms", ms(len(got)), tc.want)
			}
		})
	}
}

func TestTrimSilenceFadesTheCuts(t *testing.T) {
	// A constant floor below the threshold (~-56 dBFS) means the cuts land on
	// non-zero samples, so a missing fade would show up as a step at the edge.
	const floor, loud = 50, 10000
	in := make([]int16, sr*1900/1000)
	for i := range in {
		in[i] = floor
		if i >= sr*300/1000 && i < sr*1300/1000 {
			in[i] = loud
		}
	}
	got := TrimSilence(in, sr)

	if got[0] != 0 || got[len(got)-1] != 0 {
		t.Errorf("edges %d … %d, want 0 … 0 (faded)", got[0], got[len(got)-1])
	}
	fade := sr * trimFadeMs / 1000
	for i := 1; i < fade; i++ {
		if got[i] < got[i-1] {
			t.Fatalf("fade-in not monotonic at %d: %d < %d", i, got[i], got[i-1])
		}
	}
	if got[fade] != floor {
		t.Errorf("sample after the fade = %d, want the untouched floor %d", got[fade], floor)
	}
	lead := sr * trimLeadMs / 1000
	if got[lead] != loud {
		t.Errorf("sample after the 40 ms margin = %d, want untouched %d", got[lead], loud)
	}
}

func TestLongestSilence(t *testing.T) {
	cases := []struct {
		name string
		in   []int16
		want time.Duration
	}{
		{name: "empty", in: nil, want: 0},
		{name: "no speech", in: silence(3000), want: 0},
		{name: "continuous speech", in: tone(1500, -20), want: 0},
		{
			// Edge silence is not internal silence.
			name: "edges ignored",
			in:   concat(silence(900), tone(500, -20), silence(900)),
			want: 0,
		},
		{
			name: "sentence pause",
			in:   concat(tone(400, -20), silence(600), tone(400, -20)),
			want: 600 * time.Millisecond,
		},
		{
			name: "stall longer than two seconds",
			in:   concat(tone(400, -20), silence(300), tone(300, -20), silence(2500), tone(400, -20)),
			want: 2500 * time.Millisecond,
		},
		{
			name: "quiet breath inside a pause does not split it",
			in:   concat(tone(400, -20), silence(1000), tone(1000, -60), tone(400, -20)),
			want: 2000 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LongestSilence(tc.in, sr)
			if !near(got, tc.want, 20*time.Millisecond) {
				t.Errorf("got %v, want %v ±20ms", got, tc.want)
			}
		})
	}
	if got := LongestSilence(tone(100, -20), 0); got != 0 {
		t.Errorf("invalid rate: got %v, want 0", got)
	}
}

func TestLevel(t *testing.T) {
	ceiling := int(math.Round(32768 * math.Pow(10, LevelPeakCeilingDBFS/20)))

	t.Run("quiet voice raised to target", func(t *testing.T) {
		in := tone(1000, -31)
		got := Level(in, LevelTargetDBFS, LevelPeakCeilingDBFS)
		if r := rmsDBFS(got); math.Abs(r-LevelTargetDBFS) > 0.05 {
			t.Errorf("rms %.2f dBFS, want %.1f", r, LevelTargetDBFS)
		}
		if rmsDBFS(in) > -30 {
			t.Error("input was modified")
		}
	})

	t.Run("loud voice lowered to target", func(t *testing.T) {
		got := Level(tone(1000, -12), LevelTargetDBFS, LevelPeakCeilingDBFS)
		if r := rmsDBFS(got); math.Abs(r-LevelTargetDBFS) > 0.05 {
			t.Errorf("rms %.2f dBFS, want %.1f", r, LevelTargetDBFS)
		}
	})

	t.Run("peak cap wins over the target", func(t *testing.T) {
		// Quiet body with one spike: reaching -22 RMS would push the spike
		// past full scale, so the gain stops at the -1 dBFS ceiling.
		in := tone(1000, -40)
		in[sr/2] = 16000
		got := Level(in, LevelTargetDBFS, LevelPeakCeilingDBFS)
		if p := peakAbs(got); p > ceiling || p < ceiling-2 {
			t.Errorf("peak %d, want the ceiling %d", p, ceiling)
		}
		if r := rmsDBFS(got); r >= LevelTargetDBFS {
			t.Errorf("rms %.2f dBFS, want below target when capped", r)
		}
	})

	t.Run("clips instead of wrapping", func(t *testing.T) {
		// A ceiling above full scale lets the gain overshoot; samples must
		// saturate at int16 bounds, not wrap to the opposite sign.
		got := Level(tone(200, -6), 0, 12)
		if peakAbs(got) < math.MaxInt16 {
			t.Errorf("peak %d, expected saturation", peakAbs(got))
		}
		pos := tone(200, -6)
		for i := range got {
			if pos[i] > 0 && got[i] < 0 || pos[i] < 0 && got[i] > 0 {
				t.Fatalf("sample %d changed sign: %d -> %d", i, pos[i], got[i])
			}
		}
	})

	t.Run("silence and empty unchanged", func(t *testing.T) {
		if got := Level(nil, -22, -1); len(got) != 0 {
			t.Errorf("empty: got %d samples", len(got))
		}
		z := silence(100)
		if got := Level(z, -22, -1); !slices.Equal(got, z) {
			t.Error("silence changed")
		}
	})
}

func TestSilenceAndDuration(t *testing.T) {
	if n := len(Silence(24000, 450)); n != 10800 {
		t.Errorf("Silence(24000, 450) = %d samples, want 10800", n)
	}
	if n := len(Silence(24000, -5)); n != 0 {
		t.Errorf("negative ms: %d samples", n)
	}
	for _, v := range Silence(24000, 10) {
		if v != 0 {
			t.Fatal("silence must be digital zeros")
		}
	}

	cases := []struct {
		n, rate int
		want    time.Duration
	}{
		{24000, 24000, time.Second},
		{1920, 24000, 80 * time.Millisecond}, // one TTS token
		{21_600_000, 24000, 15 * time.Minute},
		{100, 0, 0},
		{-1, 24000, 0},
	}
	for _, tc := range cases {
		if got := Duration(tc.n, tc.rate); got != tc.want {
			t.Errorf("Duration(%d, %d) = %v, want %v", tc.n, tc.rate, got, tc.want)
		}
	}
}
