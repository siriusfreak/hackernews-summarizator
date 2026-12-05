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

// Stages of Produce: Result.Stage names the one an attempt failed in.
const (
	// StagePreflight: the TTS service was down or lacks a voice; no script
	// was written.
	StagePreflight = "preflight"
	// StageWrite: the writer produced no script.
	StageWrite = "write"
	// StageScript: the script was written but cannot be rendered — more of
	// its text failed to synthesize than the drop budget allows, or nothing
	// was left to say after cleanup.
	StageScript = "script"
	// StageRender: synthesis failed for a reason outside the script: the TTS
	// service went down, or the job ran out of time.
	StageRender = "render"
	// StageEncode: ffmpeg or the file system failed.
	StageEncode = "encode"
)

// ScriptReusable reports whether an attempt that failed in stage left a
// script worth rendering again as is: it was written and judged, and the
// failure lay with the services rather than with the text. Rendering it with
// ProduceScript skips the ~2 minutes and ~15 LLM calls of writing a new one,
// and the episode stays the script that already passed the judge.
func ScriptReusable(stage string) bool {
	return stage == StageRender || stage == StageEncode
}

// Result describes a produced episode.
type Result struct {
	Script    Script
	Duration  time.Duration
	SizeBytes int64
	// Stage is where a failed attempt stopped (the Stage constants); empty on
	// success.
	Stage string

	WriteStats  WriteStats
	RenderStats RenderStats
	EncodeStats audio.EncodeStats // the MP3's measured true peak and any trim
	// Wall time per stage.
	WriteTime, RenderTime, EncodeTime time.Duration
}

// Produce checks that the TTS service is ready (see Renderer.Preflight),
// writes the script for d, renders it and encodes the MP3 to dstPath. The
// file appears at dstPath only when complete (see ProduceScript). The check
// comes first so a TTS that is down fails the attempt within seconds, before
// the script's LLM calls are paid for; it does not make the episode come out
// any sooner.
func Produce(ctx context.Context, d domain.Digest, w *Writer, r *Renderer, tags audio.Tags, dstPath string) (Result, error) {
	if err := r.Preflight(ctx); err != nil {
		return Result{Stage: StagePreflight}, err
	}
	start := time.Now()
	s, ws, err := w.WriteWithStats(ctx, d)
	writeTime := time.Since(start)
	if err != nil {
		return Result{Stage: StageWrite, WriteStats: ws, WriteTime: writeTime}, fmt.Errorf("write script: %w", err)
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
// name check rejects. On error the Result still carries the script, the
// render stats for the log and the Stage that failed.
func ProduceScript(ctx context.Context, s Script, r *Renderer, tags audio.Tags, dstPath string) (Result, error) {
	res := Result{Script: s}

	start := time.Now()
	pcm, rate, rs, err := r.RenderWithStats(ctx, s)
	res.RenderStats, res.RenderTime = rs, time.Since(start)
	if err != nil {
		res.Stage = StageRender
		if scriptAtFault(err) {
			res.Stage = StageScript
		}
		return res, err
	}
	res.Duration = audio.Duration(len(pcm), rate)

	start = time.Now()
	size, es, err := encodeAtomically(ctx, pcm, rate, tags, dstPath)
	res.EncodeStats, res.EncodeTime = es, time.Since(start)
	if err != nil {
		res.Stage = StageEncode
		return res, err
	}
	res.SizeBytes = size
	switch {
	case !es.Measured:
		r.logger.Warn("podcast: the mp3's true peak could not be measured, episode kept unchecked",
			"encodes", es.Encodes, "trim_db", es.Trim)
	case es.TruePeak > audio.MaxTruePeak:
		r.logger.Warn("podcast: the mp3's true peak is still over the ceiling, episode kept",
			"true_peak_dbtp", es.TruePeak, "ceiling", audio.MaxTruePeak, "encodes", es.Encodes, "trim_db", es.Trim)
	case es.Encodes > 1:
		r.logger.Info("podcast: the mp3's true peak was over the ceiling, re-encoded quieter",
			"true_peak_dbtp", es.TruePeak, "ceiling", audio.MaxTruePeak, "encodes", es.Encodes, "trim_db", es.Trim)
	}
	return res, nil
}

// encodeAtomically encodes into a temporary file in dstPath's directory, syncs
// it and renames it to dstPath. It returns the final size and what the
// encoder measured.
func encodeAtomically(ctx context.Context, pcm []int16, sampleRate int, tags audio.Tags, dstPath string) (int64, audio.EncodeStats, error) {
	dir, base := filepath.Split(dstPath)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, "."+base+".*"+tempSuffix)
	if err != nil {
		return 0, audio.EncodeStats{}, fmt.Errorf("encode: temp file: %w", err)
	}
	tmp := f.Name()
	_ = f.Close()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(tmp)
		}
	}()

	es, err := audio.EncodeMP3WithStats(ctx, pcm, sampleRate, tags, tmp)
	if err != nil {
		return 0, es, err
	}
	// CreateTemp made the file 0600 and ffmpeg keeps an existing file's mode.
	if err := os.Chmod(tmp, 0o644); err != nil {
		return 0, es, fmt.Errorf("encode: chmod: %w", err)
	}
	if err := syncFile(tmp); err != nil {
		return 0, es, fmt.Errorf("encode: sync: %w", err)
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		return 0, es, fmt.Errorf("encode: rename into place: %w", err)
	}
	done = true
	// The rename is durable only once the directory is synced. Not every
	// filesystem supports that (some NFS setups refuse); the file itself is
	// already complete, so a failure here is not worth failing the episode.
	_ = syncFile(dir)

	st, err := os.Stat(dstPath)
	if err != nil {
		return 0, es, fmt.Errorf("encode: stat result: %w", err)
	}
	return st.Size(), es, nil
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
