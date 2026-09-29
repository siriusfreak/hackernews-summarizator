package podcast

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/domain"
)

// coverJPEG is the show's art: 320×320 and well under 200 kB, the limits of
// Telegram's sendAudio thumbnail, so one file serves as both the thumbnail
// and the MP3's attached picture.
//
//go:embed cover.jpg
var coverJPEG []byte

// Cover returns the show's cover art (JPEG). The caller gets its own copy.
func Cover() []byte { return slices.Clone(coverJPEG) }

// EpisodeTags are the ID3 tags of the episode made from d: the digest's title,
// the show as artist and album, the digest's date in loc (nil = UTC), its page
// as the comment, and the cover.
func EpisodeTags(d domain.Digest, showName string, loc *time.Location) audio.Tags {
	if loc == nil {
		loc = time.UTC
	}
	return audio.Tags{
		Title:   d.Title,
		Artist:  showName,
		Album:   showName,
		Date:    episodeInstant(d).In(loc).Format("2006-01-02"),
		Comment: d.URL,
		Cover:   Cover(),
	}
}

// Result describes a produced episode.
type Result struct {
	Script    Script
	Duration  time.Duration
	SizeBytes int64

	WriteStats  WriteStats
	RenderStats RenderStats
	// Wall time per stage.
	WriteTime, RenderTime, EncodeTime time.Duration
}

// Produce writes the script for d, renders it and encodes the MP3 to
// dstPath. The file appears at dstPath only when complete (see ProduceScript).
func Produce(ctx context.Context, d domain.Digest, w *Writer, r *Renderer, tags audio.Tags, dstPath string) (Result, error) {
	start := time.Now()
	s, ws, err := w.WriteWithStats(ctx, d)
	writeTime := time.Since(start)
	if err != nil {
		return Result{WriteStats: ws, WriteTime: writeTime}, fmt.Errorf("write script: %w", err)
	}
	res, err := ProduceScript(ctx, s, r, tags, dstPath)
	res.WriteStats, res.WriteTime = ws, writeTime
	return res, err
}

// ProduceScript renders an existing script and encodes it to dstPath.
//
// ffmpeg writes a hidden temporary file next to dstPath, which is synced and
// renamed into place: the web server serves whatever sits at dstPath, and a
// half-written MP3 (a crash, a full volume) must never be what a listener or
// Telegram gets. The temporary name starts with a dot, which the site's file
// name check rejects. On error the Result still carries the script and the
// render stats for the log.
func ProduceScript(ctx context.Context, s Script, r *Renderer, tags audio.Tags, dstPath string) (Result, error) {
	res := Result{Script: s}

	start := time.Now()
	pcm, rate, rs, err := r.RenderWithStats(ctx, s)
	res.RenderStats, res.RenderTime = rs, time.Since(start)
	if err != nil {
		return res, err
	}
	res.Duration = audio.Duration(len(pcm), rate)

	start = time.Now()
	size, err := encodeAtomically(ctx, pcm, rate, tags, dstPath)
	res.EncodeTime = time.Since(start)
	if err != nil {
		return res, err
	}
	res.SizeBytes = size
	return res, nil
}

// encodeAtomically encodes into a temporary file in dstPath's directory, syncs
// it and renames it to dstPath. It returns the final size.
func encodeAtomically(ctx context.Context, pcm []int16, sampleRate int, tags audio.Tags, dstPath string) (int64, error) {
	dir, base := filepath.Split(dstPath)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, "."+base+".*"+tempSuffix)
	if err != nil {
		return 0, fmt.Errorf("encode: temp file: %w", err)
	}
	tmp := f.Name()
	_ = f.Close()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(tmp)
		}
	}()

	if err := audio.EncodeMP3(ctx, pcm, sampleRate, tags, tmp); err != nil {
		return 0, err
	}
	// CreateTemp made the file 0600 and ffmpeg keeps an existing file's mode.
	if err := os.Chmod(tmp, 0o644); err != nil {
		return 0, fmt.Errorf("encode: chmod: %w", err)
	}
	if err := syncFile(tmp); err != nil {
		return 0, fmt.Errorf("encode: sync: %w", err)
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		return 0, fmt.Errorf("encode: rename into place: %w", err)
	}
	done = true
	// The rename is durable only once the directory is synced. Not every
	// filesystem supports that (some NFS setups refuse); the file itself is
	// already complete, so a failure here is not worth failing the episode.
	_ = syncFile(dir)

	st, err := os.Stat(dstPath)
	if err != nil {
		return 0, fmt.Errorf("encode: stat result: %w", err)
	}
	return st.Size(), nil
}

// tempSuffix marks unfinished encodes; the worker removes stale ones.
const tempSuffix = ".tmp"

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	serr := f.Sync()
	cerr := f.Close()
	if serr != nil {
		return serr
	}
	return cerr
}
