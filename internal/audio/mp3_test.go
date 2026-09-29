package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMP3ArgsWithCover(t *testing.T) {
	args := mp3Args(24000, Tags{Title: "Выпуск", Artist: "Шоу", Date: "2026-09-29"}, "/tmp/c.jpg", "/out/x.mp3.tmp", 0)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-f s16le -ar 24000 -ac 1 -i pipe:0 -i /tmp/c.jpg",
		"-map 0:a:0 -map 1:v:0",
		"-filter:a loudnorm=I=-15.7:TP=-3:LRA=11 -ar 44100 -ac 1 -c:a libmp3lame -b:a 64k",
		"-c:v copy -disposition:v:0 attached_pic",
		"-id3v2_version 3 -write_id3v1 0",
		"-metadata title=Выпуск",
		"-metadata date=2026-09-29",
		"-metadata genre=Podcast -metadata language=rus",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q:\n%s", want, joined)
		}
	}
	// Titles with spaces stay ONE argument: there is no shell to split them.
	if !slices.Contains(args, "title=Album cover") {
		t.Error(`"title=Album cover" must be a single argument`)
	}
	if got := args[len(args)-3:]; !slices.Equal(got, []string{"-f", "mp3", "/out/x.mp3.tmp"}) {
		t.Errorf("output args %v, want explicit -f mp3 then the path", got)
	}
	for _, empty := range []string{"-metadata album=", "-metadata comment="} {
		if strings.Contains(joined, empty) {
			t.Errorf("empty tag written (%q):\n%s", empty, joined)
		}
	}
}

func TestMP3ArgsWithoutCover(t *testing.T) {
	args := mp3Args(24000, Tags{Title: "x"}, "", "out.mp3", 0)
	joined := strings.Join(args, " ")
	if n := strings.Count(joined, "-i "); n != 1 {
		t.Errorf("%d inputs, want only the PCM pipe:\n%s", n, joined)
	}
	for _, unwanted := range []string{"1:v:0", "attached_pic", "-c:v"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("args without a cover contain %q:\n%s", unwanted, joined)
		}
	}
}

func TestMP3ArgsTrimComesAfterLoudnorm(t *testing.T) {
	joined := strings.Join(mp3Args(24000, Tags{}, "", "out.mp3", -0.6000000000000001), " ")
	if !strings.Contains(joined, "-filter:a loudnorm=I=-15.7:TP=-3:LRA=11,volume=-0.60dB -ar 44100") {
		t.Errorf("args lack the trim after loudnorm:\n%s", joined)
	}
}

func TestPCMReaderIsLittleEndian(t *testing.T) {
	pcm := []int16{0x0102, -2, 0x7fff, -0x8000, 5}
	want := le16(pcm...)
	// Odd buffer sizes split samples across Read calls.
	for _, size := range []int{1, 3, 4, 64} {
		r := &pcmReader{pcm: pcm}
		var got bytes.Buffer
		buf := make([]byte, size)
		for {
			n, err := r.Read(buf)
			got.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Errorf("buffer %d: got % x, want % x", size, got.Bytes(), want)
		}
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tb := &tailBuffer{max: 8}
	tb.Write([]byte("first line\n"))
	tb.Write([]byte("last"))
	if got := tb.String(); got != "ine\nlast" {
		t.Errorf("got %q", got)
	}
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not in PATH", bin)
		}
	}
}

// speechLike is 3 s of a 180 Hz tone with a syllable-rate envelope, so
// loudnorm sees something resembling speech dynamics.
func speechLike() []int16 {
	out := make([]int16, 3*sr)
	for i := range out {
		tt := float64(i) / sr
		env := 0.5 + 0.5*math.Sin(2*math.Pi*4*tt)
		out[i] = clip16(8000 * env * math.Sin(2*math.Pi*180*tt))
	}
	return out
}

func testCover(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for x := range 32 {
		for y := range 32 {
			img.Set(x, y, color.RGBA{R: uint8(x * 8), G: 80, B: uint8(y * 8), A: 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type probe struct {
	Streams []struct {
		CodecName   string `json:"codec_name"`
		CodecType   string `json:"codec_type"`
		SampleRate  string `json:"sample_rate"`
		Channels    int    `json:"channels"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
}

func ffprobe(t *testing.T, path string) probe {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
		"format=duration:format_tags:stream=codec_name,codec_type,sample_rate,channels:stream_disposition=attached_pic",
		"-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var p probe
	if err := json.Unmarshal(out, &p); err != nil {
		t.Fatalf("ffprobe json: %v\n%s", err, out)
	}
	return p
}

func TestEncodeMP3WithTagsAndCover(t *testing.T) {
	needFFmpeg(t)
	dst := filepath.Join(t.TempDir(), "episode.mp3.tmp") // non-.mp3 name on purpose
	tags := Tags{
		Title:   "Дайджест Хакер Ньюс — двадцать девятое сентября",
		Artist:  "Дайджест Хакер Ньюс",
		Album:   "Дайджест Хакер Ньюс",
		Date:    "2026-09-29",
		Comment: "https://digest.siriusfrk.ru/digests/2026-09-29-2",
		Cover:   testCover(t),
	}
	if err := EncodeMP3(context.Background(), speechLike(), sr, tags, dst); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte("ID3\x03")) {
		t.Errorf("file starts with % x, want an ID3v2.3 header", b[:4])
	}
	if len(b) >= 128 && string(b[len(b)-128:len(b)-125]) == "TAG" {
		t.Error("ID3v1 trailer written, want none")
	}
	for _, frame := range []string{"TIT2", "TPE1", "TALB", "TCON", "TLAN", "APIC"} {
		if !bytes.Contains(b[:min(len(b), 64<<10)], []byte(frame)) {
			t.Errorf("ID3 frame %s missing", frame)
		}
	}

	p := ffprobe(t, dst)
	var sawAudio, sawCover bool
	for _, s := range p.Streams {
		switch s.CodecType {
		case "audio":
			sawAudio = true
			if s.CodecName != "mp3" || s.SampleRate != "44100" || s.Channels != 1 {
				t.Errorf("audio stream %s %s Hz %d ch, want mp3 44100 Hz mono", s.CodecName, s.SampleRate, s.Channels)
			}
		case "video":
			sawCover = true
			if s.CodecName != "mjpeg" || s.Disposition.AttachedPic != 1 {
				t.Errorf("cover stream %s attached_pic=%d, want mjpeg attached_pic=1", s.CodecName, s.Disposition.AttachedPic)
			}
		}
	}
	if !sawAudio || !sawCover {
		t.Errorf("streams: audio %v cover %v, want both", sawAudio, sawCover)
	}
	if d, _ := strconv.ParseFloat(p.Format.Duration, 64); math.Abs(d-3) > 0.15 {
		t.Errorf("duration %.3f s, want ~3 s", d)
	}
	for k, want := range map[string]string{
		"title": tags.Title, "artist": tags.Artist, "album": tags.Album, "date": tags.Date,
		"comment": tags.Comment, "genre": "Podcast", "language": "rus",
	} {
		if got := p.Format.Tags[k]; got != want {
			t.Errorf("tag %s = %q, want %q", k, got, want)
		}
	}
}

// TestEncodeMP3LeavesTruePeakHeadroom guards the limiter's ceiling: the
// finished file must be under MaxTruePeak, and on this signal in one encode.
// libmp3lame at 64k overshoots loudnorm's TP: here TP=-1.5 ends at -1.3 dBTP
// and TP=-2 at -1.2, which would cost a second encode, while TP=-3 lands at
// -2.3.
func TestEncodeMP3LeavesTruePeakHeadroom(t *testing.T) {
	needFFmpeg(t)
	dst := filepath.Join(t.TempDir(), "peak.mp3")
	st, err := EncodeMP3WithStats(context.Background(), voicedSpeech(60, 2), sr, Tags{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	tp := truePeak(t, dst)
	if tp > MaxTruePeak {
		t.Errorf("true peak %.1f dBTP, want at most %.1f", tp, MaxTruePeak)
	}
	if !st.Measured || math.Abs(st.TruePeak-tp) > 0.05 || st.Encodes != 1 || st.Trim != 0 {
		t.Errorf("stats %+v (meter reads %.1f); want one untrimmed encode", st, tp)
	}
}

func TestEncodeMP3TrimsAPeakOverTheCeiling(t *testing.T) {
	needFFmpeg(t)
	// The signal lands at -2.3 dBTP; a lower ceiling forces the re-encode.
	defer func(c float64) { truePeakCeiling = c }(truePeakCeiling)
	truePeakCeiling = -2.8

	dst := filepath.Join(t.TempDir(), "peak.mp3")
	st, err := EncodeMP3WithStats(context.Background(), voicedSpeech(60, 2), sr, Tags{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	tp := truePeak(t, dst)
	if st.Encodes < 2 || st.Trim > -trimMargin || !st.Measured || math.Abs(st.TruePeak-tp) > 0.05 {
		t.Fatalf("stats %+v (meter reads %.1f); want a trimmed re-encode", st, tp)
	}
	if tp > truePeakCeiling && st.Encodes < maxEncodes {
		t.Errorf("stopped at %.1f dBTP after %d encodes, over the %.1f ceiling", tp, st.Encodes, truePeakCeiling)
	}
	if d, _ := strconv.ParseFloat(ffprobe(t, dst).Format.Duration, 64); math.Abs(d-60) > 5 {
		t.Errorf("re-encoded file lasts %.1f s", d)
	}
}

func TestMeasureTruePeakFailsOnANonAudioFile(t *testing.T) {
	needFFmpeg(t)
	ffmpeg, _ := exec.LookPath("ffmpeg")
	path := filepath.Join(t.TempDir(), "x.mp3")
	if err := os.WriteFile(path, []byte("not audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := measureTruePeak(context.Background(), ffmpeg, path); err == nil {
		t.Error("measured a file that is not audio")
	}
}

// voicedSpeech is a deterministic stand-in for a rendered episode: chunks of a
// glottal pulse train (100–220 Hz, with vibrato) through two formant
// resonators under a syllable-rate envelope, each chunk levelled the way the
// renderer levels a TTS chunk, with pauses between them. A pulse train has
// the crest factor and the high harmonics of voiced speech, which is what
// makes the encoder overshoot; a sine like speechLike's does not.
func voicedSpeech(seconds int, seed uint64) []int16 {
	rng := rand.New(rand.NewPCG(seed, 1))
	var out []int16
	for len(out) < seconds*sr {
		chunk := make([]float64, sr*(3+rng.IntN(6)))
		f0 := 100 + 120*rng.Float64()
		var res [2]struct{ c1, c2, y1, y2 float64 }
		for k, f := range []float64{500 + 400*rng.Float64(), 1200 + 1000*rng.Float64()} {
			r := 0.97 - 0.02*float64(k)
			res[k].c1, res[k].c2 = 2*r*math.Cos(2*math.Pi*f/sr), -r*r
		}
		phase, peak := 0.0, 0.0
		for i := range chunk {
			tt := float64(i) / sr
			phase += f0 * (1 + 0.15*math.Sin(2*math.Pi*0.7*tt)) / sr
			x := 0.0
			if phase >= 1 {
				phase, x = phase-1, 1
			}
			v := 0.0
			for k := range res {
				y := x + res[k].c1*res[k].y1 + res[k].c2*res[k].y2
				res[k].y2, res[k].y1 = res[k].y1, y
				v += y / float64(k+1)
			}
			chunk[i] = math.Max(0, math.Sin(2*math.Pi*4.5*tt)) * v
			peak = math.Max(peak, math.Abs(chunk[i]))
		}
		pcm := make([]int16, len(chunk))
		for i, v := range chunk {
			pcm[i] = clip16(v / peak * 20000)
		}
		out = append(out, Level(pcm, LevelTargetDBFS, LevelPeakCeilingDBFS)...)
		out = append(out, Silence(sr, 300+rng.IntN(900))...)
	}
	return out
}

// meterSummaryRe reads the true peak from the whole ebur128 summary. It is
// the test's own reading, kept apart from measureTruePeak's.
var meterSummaryRe = regexp.MustCompile(`(?s)Summary:.*True peak:\s+Peak:\s+(-?[0-9.]+|-inf) dBFS`)

// truePeak measures a file's true peak (dBTP) with ffmpeg's EBU R128 meter.
func truePeak(t *testing.T, path string) float64 {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-nostats", "-i", path,
		"-filter_complex", "ebur128=peak=true", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg ebur128: %v\n%s", err, out)
	}
	m := meterSummaryRe.FindSubmatch(out)
	if m == nil {
		t.Fatalf("no true peak in ffmpeg's summary:\n%s", out)
	}
	tp, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		t.Fatalf("true peak %q: %v", m[1], err)
	}
	return tp
}

func TestEncodeMP3WithoutCover(t *testing.T) {
	needFFmpeg(t)
	dst := filepath.Join(t.TempDir(), "plain.mp3")
	if err := EncodeMP3(context.Background(), speechLike(), sr, Tags{Title: "x"}, dst); err != nil {
		t.Fatal(err)
	}
	p := ffprobe(t, dst)
	if len(p.Streams) != 1 || p.Streams[0].CodecType != "audio" {
		t.Errorf("streams %+v, want a single audio stream", p.Streams)
	}
}

func TestEncodeMP3Failures(t *testing.T) {
	needFFmpeg(t)

	t.Run("no audio", func(t *testing.T) {
		if err := EncodeMP3(context.Background(), nil, sr, Tags{}, filepath.Join(t.TempDir(), "a.mp3")); err == nil {
			t.Fatal("want an error for empty PCM")
		}
	})

	t.Run("ffmpeg error carries stderr", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "missing-dir", "a.mp3")
		err := EncodeMP3(context.Background(), speechLike(), sr, Tags{}, dst)
		if err == nil {
			t.Fatal("want an error for an unwritable path")
		}
		if !strings.Contains(err.Error(), "missing-dir") {
			t.Errorf("error %q does not carry ffmpeg's stderr", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dst := filepath.Join(t.TempDir(), "a.mp3")
		err := EncodeMP3(ctx, speechLike(), sr, Tags{}, dst)
		if err == nil {
			t.Fatal("want an error for a cancelled context")
		}
		if _, statErr := os.Stat(dst); statErr == nil {
			t.Error("partial output left behind")
		}
	})

	t.Run("ffmpeg missing", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		err := EncodeMP3(context.Background(), speechLike(), sr, Tags{}, filepath.Join(t.TempDir(), "a.mp3"))
		if err == nil || !strings.Contains(err.Error(), "ffmpeg") {
			t.Fatalf("err = %v, want a clear ffmpeg-not-found error", err)
		}
	})
}
