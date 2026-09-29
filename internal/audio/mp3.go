package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Tags are the ID3 fields written into the episode. Empty strings are omitted.
type Tags struct {
	Title, Artist, Album, Date, Comment string
	Cover                               []byte // JPEG; embedded as attached picture when non-empty
}

// stderrTailBytes bounds how much of ffmpeg's stderr ends up in an error: with
// -loglevel error the useful line is the last one.
const stderrTailBytes = 2048

// MaxTruePeak is the ceiling (dBTP) EncodeMP3 holds an episode's true peak to,
// as ffmpeg's EBU R128 meter reads the finished MP3: below the -1 dBTP that
// podcast platforms and EBU R128 ask for, with room for a player's own
// resampling.
const MaxTruePeak = -1.5

const (
	// maxEncodes bounds the encodes one episode may take when its true peak
	// keeps landing over the ceiling; the last one is kept either way.
	maxEncodes = 3
	// trimMargin is how far under the ceiling a re-encode aims. The codec's
	// overshoot moves erratically with the gain: a 0.3 dB trim lowered one
	// render's peak by only 0.1 dB, while each of ten trims of 0.5 to 2 dB on
	// two renders lowered it by at least 0.7 dB.
	trimMargin = 0.5
)

// truePeakCeiling is MaxTruePeak; tests lower it to force a re-encode.
var truePeakCeiling = MaxTruePeak

// EncodeStats is what EncodeMP3WithStats measured on the file it kept.
type EncodeStats struct {
	// TruePeak is the MP3's true peak in dBTP; meaningless unless Measured.
	TruePeak float64
	Measured bool
	// Trim is the gain in dB (0 or negative) applied after loudnorm to bring
	// the true peak under MaxTruePeak.
	Trim    float64
	Encodes int
}

// EncodeMP3 pipes PCM into ffmpeg (loudnorm, 44.1 kHz mono libmp3lame 64k,
// ID3v2.3 tags, cover) and writes dstPath, re-encoding it a little quieter if
// its true peak lands over MaxTruePeak. On failure the partial file is
// removed and the error carries the tail of ffmpeg's stderr.
//
// Measured choices: single-pass loudnorm at I=-15.7:TP=-3 lands real episodes
// at -16.6 LUFS (two-pass stays "dynamic" for speech, so it buys nothing).
// The MP3 encoder then overshoots loudnorm's limiter by 0.7 to 1.7 dB on
// fresh renders of one script (loudnorm's 44.1 kHz output peaks exactly at
// TP, the MP3 made from it does not), and no static setting bounds that: at
// TP=-1.5 renders came out at -0.6 to -1.5 dBTP, at TP=-3 at -1.3 to -2.4
// (2 of 8 over -1.5), TP=-4 still gave -1.5 on one input, and LAME's quality
// setting alone moved that input between -0.7 and -3.3. So the finished file
// is measured (~2.6 s for 14 minutes) and, when over the ceiling, encoded
// again with the gain trimmed after loudnorm (see trimMargin). TP=-3 keeps
// that to about one episode in four, and I=-15.7 makes up the loudness the
// tighter limiter takes (I=-16 lands at -16.7 to -17.0 LUFS). A trimmed
// episode is quieter by the trim: -0.7 dB took one from -1.3 to -2.9 dBTP and
// to -17.3 LUFS.
//
// -ar 44100 is mandatory because loudnorm resamples to 192 kHz internally and
// the MP3 would otherwise come out at 48 kHz; 64 kbps mono is ~7.2 MB per 15
// minutes, plenty for TTS speech. The output must be a real file, not a pipe:
// the Xing/LAME header with the correct duration is written by seeking back at
// the end, and players use it for the length and seeking. -f mp3 is explicit
// so a temporary name like "x.mp3.tmp" still encodes.
func EncodeMP3(ctx context.Context, pcm []int16, sampleRate int, tags Tags, dstPath string) error {
	_, err := EncodeMP3WithStats(ctx, pcm, sampleRate, tags, dstPath)
	return err
}

// EncodeMP3WithStats is EncodeMP3 plus the true peak it measured. A failed
// measurement does not fail the encode: the file is complete, only
// unchecked (Measured is false).
func EncodeMP3WithStats(ctx context.Context, pcm []int16, sampleRate int, tags Tags, dstPath string) (EncodeStats, error) {
	var st EncodeStats
	if len(pcm) == 0 {
		return st, errors.New("encode mp3: no audio")
	}
	if sampleRate <= 0 {
		return st, fmt.Errorf("encode mp3: invalid sample rate %d", sampleRate)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return st, fmt.Errorf("encode mp3: ffmpeg with libmp3lame is required but was not found in PATH: %w", err)
	}

	coverPath := ""
	if len(tags.Cover) > 0 {
		// ffmpeg reads the PCM from stdin, so the cover needs a file of its own.
		f, err := os.CreateTemp("", "podcast-cover-*.jpg")
		if err != nil {
			return st, fmt.Errorf("encode mp3: cover temp file: %w", err)
		}
		coverPath = f.Name()
		defer os.Remove(coverPath)
		_, werr := f.Write(tags.Cover)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return st, fmt.Errorf("encode mp3: write cover temp file: %w", werr)
		}
	}

	for {
		st.Encodes++
		if err := encodeOnce(ctx, ffmpeg, mp3Args(sampleRate, tags, coverPath, dstPath, st.Trim), pcm, dstPath); err != nil {
			return st, err
		}
		tp, err := measureTruePeak(ctx, ffmpeg, dstPath)
		if err != nil {
			if ctx.Err() != nil {
				_ = os.Remove(dstPath)
				return st, fmt.Errorf("encode mp3: %w", ctx.Err())
			}
			st.Measured = false
			return st, nil
		}
		st.TruePeak, st.Measured = tp, true
		if tp <= truePeakCeiling || st.Encodes >= maxEncodes {
			return st, nil
		}
		st.Trim += truePeakCeiling - tp - trimMargin
	}
}

// encodeOnce runs one ffmpeg encode of pcm to dstPath.
func encodeOnce(ctx context.Context, ffmpeg string, args []string, pcm []int16, dstPath string) error {
	stderr := &tailBuffer{max: stderrTailBytes}
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Stdin = &pcmReader{pcm: pcm}
	cmd.Stderr = stderr
	// Bounds how long Wait lingers on the stdin copy after ffmpeg is killed.
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		_ = os.Remove(dstPath)
		if ctx.Err() != nil {
			return fmt.Errorf("encode mp3: %w", ctx.Err())
		}
		if tail := stderr.String(); tail != "" {
			return fmt.Errorf("encode mp3: ffmpeg: %w: %s", err, tail)
		}
		return fmt.Errorf("encode mp3: ffmpeg: %w", err)
	}

	st, err := os.Stat(dstPath)
	if err != nil {
		return fmt.Errorf("encode mp3: output missing: %w", err)
	}
	if st.Size() == 0 {
		_ = os.Remove(dstPath)
		return fmt.Errorf("encode mp3: ffmpeg wrote an empty file: %s", stderr.String())
	}
	return nil
}

// truePeakRe finds the true peak in the summary ffmpeg's ebur128 filter logs
// at the end of a run.
var truePeakRe = regexp.MustCompile(`True peak:\s+Peak:\s+(-?[0-9.]+|-inf) dBFS`)

// measureTruePeak reads the true peak (dBTP) of the audio file at path with
// ffmpeg's EBU R128 meter, which oversamples 4× as the standard asks — the
// reading loudness tools and platforms go by.
func measureTruePeak(ctx context.Context, ffmpeg, path string) (float64, error) {
	out := &tailBuffer{max: 4096}
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostats", "-i", path,
		"-map", "0:a:0", "-af", "ebur128=peak=true:framelog=quiet", "-f", "null", "-")
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("measure true peak: ffmpeg: %w: %s", err, out.String())
	}
	m := truePeakRe.FindAllStringSubmatch(out.String(), -1)
	if len(m) == 0 {
		return 0, fmt.Errorf("measure true peak: no summary in ffmpeg's output: %s", out.String())
	}
	return strconv.ParseFloat(m[len(m)-1][1], 64)
}

// mp3Args builds one ffmpeg encode. Each argument is its own exec string — no
// shell, so titles need no quoting. Without a cover there is no second input
// and no video mapping. trim (dB, 0 or negative) is applied after loudnorm.
func mp3Args(sampleRate int, tags Tags, coverPath, dstPath string, trim float64) []string {
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "s16le", "-ar", strconv.Itoa(sampleRate), "-ac", "1", "-i", "pipe:0",
	}
	if coverPath != "" {
		args = append(args, "-i", coverPath)
	}
	args = append(args, "-map", "0:a:0")
	if coverPath != "" {
		args = append(args, "-map", "1:v:0")
	}
	filter := "loudnorm=I=-15.7:TP=-3:LRA=11"
	if trim != 0 {
		filter += ",volume=" + strconv.FormatFloat(trim, 'f', 2, 64) + "dB"
	}
	args = append(args,
		"-filter:a", filter,
		"-ar", "44100", "-ac", "1",
		"-c:a", "libmp3lame", "-b:a", "64k",
	)
	if coverPath != "" {
		args = append(args,
			"-c:v", "copy", "-disposition:v:0", "attached_pic",
			"-metadata:s:v:0", "title=Album cover",
			"-metadata:s:v:0", "comment=Cover (front)",
		)
	}
	args = append(args, "-id3v2_version", "3", "-write_id3v1", "0")
	for _, kv := range [][2]string{
		{"title", tags.Title},
		{"artist", tags.Artist},
		{"album", tags.Album},
		{"date", tags.Date},
		{"comment", tags.Comment},
		{"genre", "Podcast"},
		{"language", "rus"},
	} {
		if kv[1] != "" {
			args = append(args, "-metadata", kv[0]+"="+kv[1])
		}
	}
	return append(args, "-f", "mp3", dstPath)
}

// pcmReader streams samples as s16le bytes, so a 15-minute episode (~43 MB of
// PCM) is not copied into a second buffer just to reach ffmpeg's stdin.
type pcmReader struct {
	pcm []int16
	off int // byte offset into the little-endian stream
}

func (r *pcmReader) Read(p []byte) (int, error) {
	total := 2 * len(r.pcm)
	if r.off >= total {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && r.off < total {
		v := uint16(r.pcm[r.off/2])
		if r.off%2 == 1 {
			v >>= 8
		}
		p[n] = byte(v)
		n++
		r.off++
	}
	return n, nil
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), ""))
}
