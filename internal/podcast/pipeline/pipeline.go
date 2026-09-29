// Package pipeline builds the podcast writer and renderer from the service
// configuration. The service and cmd/podcastdry both use it, so a dry run
// renders exactly what production would: the same models, reasoning effort,
// voices and QA.
package pipeline

import (
	"log/slog"

	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/stt"
	"hackernews-summarizator/internal/tts"
)

// whisperLanguage is the ISO code whisper expects. The script prompts and
// speech rules are Russian-only, so the podcast is too.
const whisperLanguage = "ru"

// Pipeline is everything that turns a digest into an MP3.
type Pipeline struct {
	Show     podcast.Show
	Writer   *podcast.Writer
	Renderer *podcast.Renderer
	// WhisperQA reports whether the renderer checks chunks with whisper.
	WhisperQA bool
}

// Build wires the pipeline. judge is the digest's fact-checking model, shared
// as is: it keeps the global reasoning effort. The writer gets model instances
// of its own (see WriterLLM).
func Build(cfg *config.Config, judge adkmodel.LLM, logger *slog.Logger) *Pipeline {
	show := ShowFrom(cfg)
	writer := podcast.NewWriter(WriterLLM(cfg, logger), judge, show, cfg.SummaryLanguage, logger,
		podcast.WithLocation(cfg.DigestLocation))

	var opts []podcast.RendererOption
	if cfg.WhisperBaseURL != "" {
		opts = append(opts, podcast.WithTranscriber(stt.New(cfg.WhisperBaseURL, cfg.WhisperModel, whisperLanguage, logger)))
	}
	renderer := podcast.NewRenderer(tts.New(cfg.TTSBaseURL, cfg.TTSLanguage, logger), show, logger, opts...)
	return &Pipeline{Show: show, Writer: writer, Renderer: renderer, WhisperQA: cfg.WhisperBaseURL != ""}
}

// ShowFrom is the configured cast: host A (female voice) first.
func ShowFrom(cfg *config.Config) podcast.Show {
	return podcast.Show{
		Name: cfg.PodcastShowName,
		Hosts: [2]podcast.Host{
			{Name: cfg.PodcastHosts[0], Voice: cfg.PodcastVoices[0]},
			{Name: cfg.PodcastHosts[1], Voice: cfg.PodcastVoices[1]},
		},
	}
}

// WriterLLM builds the script writer's model: the digest's model with the
// same fallback, but reasoning effort PODCAST_REASONING_EFFORT ("none"). With
// "low" the writer burned the whole budget on hidden reasoning and answered
// nothing in 3 of 65 calls (0 of 110 with "none") and was ~3× slower. Its own
// instances, so the digest keeps its effort.
func WriterLLM(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	opts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.PodcastReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	primary := openaicompat.New(cfg.NebiusAPIKey, cfg.NebiusModel, cfg.NebiusBaseURL, opts...)
	if cfg.FallbackModel == "" {
		return primary
	}
	return openaicompat.NewFallback(primary,
		openaicompat.New(cfg.NebiusAPIKey, cfg.FallbackModel, cfg.NebiusBaseURL, opts...), logger)
}
