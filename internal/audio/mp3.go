package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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

// EncodeMP3 pipes PCM into ffmpeg (loudnorm, 44.1 kHz mono libmp3lame 64k,
// ID3v2.3 tags, cover) and writes dstPath. On failure the partial file is
// removed and the error carries the tail of ffmpeg's stderr.
//
// Measured choices: single-pass loudnorm lands at -16.7 LUFS / -1.5 dBTP
// (two-pass stays "dynamic" for speech, so it buys nothing); -ar 44100 is
// mandatory because loudnorm resamples to 192 kHz internally and the MP3 would
// otherwise come out at 48 kHz; 64 kbps mono is ~7.2 MB per 15 minutes, plenty
// for TTS speech. The output must be a real file, not a pipe: the Xing/LAME
// header with the correct duration is written by seeking back at the end, and
// players use it for the length and seeking. -f mp3 is explicit so a temporary
// name like "x.mp3.tmp" still encodes.
func EncodeMP3(ctx context.Context, pcm []int16, sampleRate int, tags Tags, dstPath string) error {
	if len(pcm) == 0 {
		return errors.New("encode mp3: no audio")
	}
	if sampleRate <= 0 {
		return fmt.Errorf("encode mp3: invalid sample rate %d", sampleRate)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("encode mp3: ffmpeg with libmp3lame is required but was not found in PATH: %w", err)
	}

	coverPath := ""
	if len(tags.Cover) > 0 {
		// ffmpeg reads the PCM from stdin, so the cover needs a file of its own.
		f, err := os.CreateTemp("", "podcast-cover-*.jpg")
		if err != nil {
			return fmt.Errorf("encode mp3: cover temp file: %w", err)
		}
		coverPath = f.Name()
		defer os.Remove(coverPath)
		_, werr := f.Write(tags.Cover)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Errorf("encode mp3: write cover temp file: %w", werr)
		}
	}

	stderr := &tailBuffer{max: stderrTailBytes}
	cmd := exec.CommandContext(ctx, ffmpeg, mp3Args(sampleRate, tags, coverPath, dstPath)...)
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

// mp3Args builds the single ffmpeg invocation. Each argument is its own exec
// string — no shell, so titles need no quoting. Without a cover there is no
// second input and no video mapping.
func mp3Args(sampleRate int, tags Tags, coverPath, dstPath string) []string {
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
	args = append(args,
		"-filter:a", "loudnorm=I=-16:TP=-1.5:LRA=11",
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
