// Command podcastdry renders the podcast of one stored digest to local files
// WITHOUT posting to Telegram or writing to the database. Use it to listen to
// an episode before the worker posts one, or to iterate on the audio.
//
//	DATABASE_URL=postgres://... NEBIUS_API_KEY=... TTS_BASE_URL=... WHISPER_BASE_URL=... \
//	  go run ./cmd/podcastdry -slug 2026-09-29-2 -out ./out
//
// It writes <out>/<slug>.txt (the script, as soon as it exists),
// <out>/<slug>.mp3 and <out>/<slug>.json (stats and wall time per stage).
// The writer, judge and renderer are built exactly as the service builds them
// (internal/podcast/pipeline), so TTS_PROFILE, TTS_BASE_URL and
// PODCAST_VOICES pick the TTS model and voices the same way.
//
// -script renders an existing script file instead of calling the LLM, for
// fast audio iteration. It touches no database and needs no API key: the
// episode is named after -slug or the script file, and -title / -published
// fill the tags and caption.
//
//	TTS_BASE_URL=https://tts-ru.i.siriusfrk.me/v1 WHISPER_BASE_URL=https://whisper.i.siriusfrk.me/v1 \
//	  go run ./cmd/podcastdry -script out/2026-09-29-2.txt -out out/ru
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/podcast/pipeline"
	"hackernews-summarizator/internal/store/postgres"
)

// runTimeout covers a slow LLM (fallbacks included) plus the whole render.
const runTimeout = time.Hour

func main() {
	slug := flag.String("slug", "", "digest slug (default: the newest digest; with -script, the script's file name)")
	out := flag.String("out", "out", "output directory")
	scriptFile := flag.String("script", "", `render this script ("Имя: реплика" lines, blank line between segments) instead of writing one; no database`)
	title := flag.String("title", "", "with -script: the episode title for the tags and caption (default: the slug)")
	published := flag.String("published", "", "with -script: when the digest was published, RFC 3339 (default: now)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	var err error
	if *scriptFile != "" {
		err = runScript(ctx, logger, *scriptFile, *slug, *title, *published, *out)
	} else {
		err = run(ctx, logger, *slug, *out)
	}
	if err != nil {
		logger.Error("podcastdry failed", "err", err)
		os.Exit(1)
	}
}

// report is <slug>.json.
type report struct {
	Slug        string              `json:"slug"`
	Title       string              `json:"title"`
	Episode     string              `json:"episode"`
	MP3         string              `json:"mp3"`
	Script      string              `json:"script"`
	DurationSec float64             `json:"durationSec"`
	SizeBytes   int64               `json:"sizeBytes"`
	Turns       int                 `json:"turns"`
	Runes       int                 `json:"runes"`
	RunesPerMin float64             `json:"runesPerMinute"`
	TTSProfile  string              `json:"ttsProfile"`
	TTS         string              `json:"tts"`
	Voices      [2]string           `json:"voices"`
	WhisperQA   bool                `json:"whisperQA"`
	Write       *podcast.WriteStats `json:"write,omitempty"`
	Render      podcast.RenderStats `json:"render"`
	Encode      audio.EncodeStats   `json:"encode"`
	Stage       string              `json:"stage,omitempty"` // where a failed run stopped (podcast.Stage*)
	WriteSec    float64             `json:"writeSec"`
	RenderSec   float64             `json:"renderSec"`
	EncodeSec   float64             `json:"encodeSec"`
	TotalSec    float64             `json:"totalSec"`
	Caption     string              `json:"caption"`
	Error       string              `json:"error,omitempty"`
}

// run writes the script of a stored digest and renders it.
func run(ctx context.Context, logger *slog.Logger, slug, outDir string) error {
	start := time.Now()
	cfg, err := config.LoadForTools()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	d, err := loadDigest(ctx, cfg.DatabaseURL, slug)
	if err != nil {
		return err
	}
	return produce(ctx, logger, cfg, d, outDir, "", start)
}

// runScript renders a script file. It reads no digest: the database is never
// opened, and no model is called, so no API key is needed.
func runScript(ctx context.Context, logger *slog.Logger, scriptFile, slug, title, published, outDir string) error {
	start := time.Now()
	cfg, err := config.LoadForRender()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	d, err := scriptDigest(scriptFile, slug, title, published)
	if err != nil {
		return err
	}
	return produce(ctx, logger, cfg, d, outDir, scriptFile, start)
}

// scriptDigest stands in for the stored digest of a script file: only its
// name, title, URL and date reach the files and the caption.
func scriptDigest(scriptFile, slug, title, published string) (domain.Digest, error) {
	if slug == "" {
		slug = strings.TrimSuffix(filepath.Base(scriptFile), filepath.Ext(scriptFile))
	}
	if title == "" {
		title = slug
	}
	d := domain.Digest{Slug: slug, Title: title, PublishedAt: time.Now()}
	if published != "" {
		t, err := time.Parse(time.RFC3339, published)
		if err != nil {
			return domain.Digest{}, fmt.Errorf("-published %q: want RFC 3339, like 2026-09-29T18:08:40Z", published)
		}
		d.PublishedAt = t
	}
	return d, nil
}

// produce renders d's episode: from scriptFile when set, else from a script
// the writer writes now.
func produce(ctx context.Context, logger *slog.Logger, cfg *config.Config, d domain.Digest, outDir, scriptFile string, start time.Time) error {
	if d.URL == "" {
		d.URL = strings.TrimRight(cfg.SiteBaseURL, "/") + "/digests/" + d.Slug
	}
	name := strings.TrimSuffix(podcast.FileName(d), ".mp3")
	if d.Slug != "" && !strings.ContainsAny(d.Slug, `/\`) && d.Slug != ".." {
		name = d.Slug
	}
	logger.Info("digest", "slug", d.Slug, "title", d.Title, "published", d.PublishedAt, "article_runes", len([]rune(d.Article)))

	pl, err := pipeline.Build(cfg, judgeLLM(cfg, logger), logger)
	if err != nil {
		return fmt.Errorf("pipeline: %w", err)
	}
	logger.Info("tts", "profile", cfg.TTSProfile, "url", cfg.TTSBaseURL, "voices", cfg.PodcastVoices,
		"whisper", cfg.WhisperBaseURL)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("output directory: %w", err)
	}
	base := filepath.Join(outDir, name)
	rep := report{Slug: d.Slug, Title: d.Title, Episode: pl.Writer.EpisodeLabel(d), MP3: base + ".mp3",
		TTSProfile: cfg.TTSProfile, TTS: cfg.TTSBaseURL, Voices: cfg.PodcastVoices, WhisperQA: pl.WhisperQA}

	// As Produce does: a TTS that is down or lacks a host's voice fails the
	// run in a second, before the LLM script is paid for.
	if err := pl.Renderer.Preflight(ctx); err != nil {
		return fmt.Errorf("%s: %w", podcast.StagePreflight, err)
	}

	var script podcast.Script
	if scriptFile != "" {
		text, err := os.ReadFile(scriptFile)
		if err != nil {
			return fmt.Errorf("read script: %w", err)
		}
		if script, err = podcast.ParseScript(string(text), pl.Show); err != nil {
			return fmt.Errorf("parse %s: %w", scriptFile, err)
		}
		rep.Script = scriptFile
		logger.Info("script loaded", "file", scriptFile, "turns", script.NumTurns(), "runes", script.Runes())
	} else {
		t0 := time.Now()
		s, ws, err := pl.Writer.WriteWithStats(ctx, d)
		rep.WriteSec = time.Since(t0).Seconds()
		if err != nil {
			return fmt.Errorf("write script: %w", err)
		}
		script, rep.Write = s, &ws
		// Saved before rendering: a failed render still leaves the script to
		// iterate on with -script.
		rep.Script = base + ".txt"
		if err := os.WriteFile(rep.Script, []byte(script.String()+"\n"), 0o644); err != nil {
			return fmt.Errorf("save script: %w", err)
		}
		logger.Info("script written", "file", rep.Script, "turns", script.NumTurns(), "runes", script.Runes(),
			"elapsed", time.Since(t0).Round(time.Second))
	}
	rep.Turns, rep.Runes = script.NumTurns(), script.Runes()

	res, err := podcast.ProduceScript(ctx, script, pl.Renderer, podcast.EpisodeTags(d, pl.Show.Name, cfg.DigestLocation), rep.MP3)
	rep.Render, rep.Encode, rep.Stage = res.RenderStats, res.EncodeStats, res.Stage
	rep.RenderSec, rep.EncodeSec = res.RenderTime.Seconds(), res.EncodeTime.Seconds()
	rep.DurationSec, rep.SizeBytes = res.Duration.Seconds(), res.SizeBytes
	if res.Duration > 0 {
		rep.RunesPerMin = float64(rep.Runes) / res.Duration.Minutes()
	}
	// The caption the worker would post: a deep dive's is worded for one story.
	rep.Caption = podcast.FramingFor(d.Kind).Caption(d.Title, d.URL, pl.Show, res.Duration)
	rep.TotalSec = time.Since(start).Seconds()
	if err != nil {
		rep.Error = err.Error()
	}
	if werr := writeReport(base+".json", rep); werr != nil {
		err = errors.Join(err, werr)
	}
	if err != nil {
		return err
	}

	logger.Info("DRY RUN: would post to Telegram (not posted)", "file", podcast.FileName(d),
		"reply_to_announcement", d.AnnounceMessageID, "caption", rep.Caption)
	rs := rep.Render
	fmt.Printf("episode:  %s\nmp3:      %s (%.1f min, %.1f MB, true peak %.1f dBTP measured=%v, %d encodes, trim %.1f dB)\nscript:   %s (%d turns, %d runes, %.0f runes/min)\nqa:       %d takes rejected %v, %d least-bad, %d dropped, %d kept with a word at the end unheard (per-chunk records: render.ChunkQA)\nstats:    %s\nwall:     write %.0fs, render %.0fs, encode %.1fs, total %.0fs\n",
		rep.Episode, rep.MP3, res.Duration.Minutes(), float64(res.SizeBytes)/1e6, rep.Encode.TruePeak, rep.Encode.Measured,
		rep.Encode.Encodes, rep.Encode.Trim, rep.Script, rep.Turns, rep.Runes, rep.RunesPerMin,
		rs.Retries, rs.Rejected, rs.LeastBad, rs.DroppedPieces, rs.TailNearMiss,
		base+".json", rep.WriteSec, rep.RenderSec, rep.EncodeSec, rep.TotalSec)
	return nil
}

// loadDigest reads the digest through a read-only connection that runs no
// migrations: pointed at production, a dry run must not change its schema.
func loadDigest(ctx context.Context, databaseURL, slug string) (domain.Digest, error) {
	st, err := postgres.OpenReadOnly(ctx, databaseURL)
	if err != nil {
		return domain.Digest{}, fmt.Errorf("store: %w", err)
	}
	defer st.Close()
	return st.DigestForPodcast(ctx, slug)
}

// judgeLLM mirrors the service's judge: the digest's judge model with the
// global reasoning effort and the same fallback.
func judgeLLM(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	opts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	primary := openaicompat.New(cfg.NebiusAPIKey, cfg.JudgeModel, cfg.NebiusBaseURL, opts...)
	if cfg.FallbackModel == "" {
		return primary
	}
	return openaicompat.NewFallback(primary,
		openaicompat.New(cfg.NebiusAPIKey, cfg.FallbackModel, cfg.NebiusBaseURL, opts...), logger)
}

func writeReport(path string, rep report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("stats: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("save stats: %w", err)
	}
	return nil
}
