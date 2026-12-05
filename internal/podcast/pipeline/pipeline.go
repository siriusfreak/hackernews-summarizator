// Package pipeline builds the podcast writer and renderer from the service
// configuration. The service and cmd/podcastdry both use it, so a dry run
// renders exactly what production would: the same models, reasoning effort,
// voices and QA.
package pipeline

import (
	"fmt"
	"log/slog"

	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/model/provider"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/podcast/voices"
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
// of its own (see WriterLLM). The renderer checks takes by the TTS profile's
// thresholds. It fails only on a configuration config.Load already refuses
// (an unknown profile or reference voice).
func Build(cfg *config.Config, judge adkmodel.LLM, logger *slog.Logger) (*Pipeline, error) {
	show, err := ShowFrom(cfg)
	if err != nil {
		return nil, err
	}
	qa, err := podcast.QAProfileFor(cfg.TTSProfile)
	if err != nil {
		return nil, err
	}
	writer := podcast.NewWriter(WriterLLM(cfg, logger), judge, show, cfg.SummaryLanguage, logger,
		podcast.WithLocation(cfg.DigestLocation))

	opts := []podcast.RendererOption{podcast.WithQAProfile(qa)}
	if qa.Name() == podcast.ProfileRussian {
		// «модель» goes to the model as «модэ́ль»: it softens the д otherwise.
		opts = append(opts, podcast.WithRespell(podcast.RespellForRussianTTS))
	}
	if cfg.WhisperBaseURL != "" {
		opts = append(opts, podcast.WithTranscriber(stt.New(cfg.WhisperBaseURL, cfg.WhisperModel, whisperLanguage, logger)))
	}
	renderer := podcast.NewRenderer(tts.New(cfg.TTSBaseURL, cfg.TTSLanguage, logger), show, logger, opts...)
	return &Pipeline{Show: show, Writer: writer, Renderer: renderer, WhisperQA: cfg.WhisperBaseURL != ""}, nil
}

// ShowFrom is the configured cast: host A (female voice) first, each with
// its voice resolved (a server voice, or an embedded reference recording).
func ShowFrom(cfg *config.Config) (podcast.Show, error) {
	show := podcast.Show{Name: cfg.PodcastShowName}
	for i := range show.Hosts {
		v, err := voices.Parse(cfg.PodcastVoices[i])
		if err != nil {
			return podcast.Show{}, fmt.Errorf("podcast voice of %s: %w", cfg.PodcastHosts[i], err)
		}
		show.Hosts[i] = podcast.Host{Name: cfg.PodcastHosts[i], Voice: v}
	}
	return show, nil
}

// WriterLLM builds the script writer's model: the digest's model with the
// same fallback, as instances of its own so the digest keeps its effort.
//
// Only the primary gets PODCAST_REASONING_EFFORT ("none"): on DeepSeek-V4-Flash
// "low" burned the whole budget on hidden reasoning and answered nothing in 3
// of 65 calls (0 of 110 with "none") and was ~3× slower.
//
// The fallback keeps REASONING_EFFORT ("low"), as it does for the digest and
// the judge. GLM-5.3 accepts "none" with HTTP 200 and then writes its English
// chain of thought and draft dialogues into the answer, closed by a lone
// </think> or, on writer-sized prompts, cut off by the token cap before it.
// With the primary forced to 404 every segment came back at 35k-49k runes and
// the script still "succeeded": 92 turns, 145,691 runes (~193 min). The same
// run on "low" (TestLiveWriterFallback): every segment on the first attempt in
// 2-7 s, 96 turns, 13,550 runes (~18 min), 0.26% Latin, no residual gate hits.
//
// On Claude (ANTHROPIC_API_KEY) none of that applies: there is no "none"
// effort and thinking is never sent as disabled, so the writer is the
// digest's model with its fallback, both on CLAUDE_EFFORT.
func WriterLLM(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	if cfg.UsesClaude() {
		return provider.Generator(cfg, logger)
	}
	primary := openaicompat.New(cfg.OpenAIAPIKey, cfg.OpenAIModel, cfg.OpenAIBaseURL,
		openaicompat.WithReasoningEffort(cfg.PodcastReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens))
	if cfg.OpenAIFallbackModel == "" {
		return primary
	}
	return openaicompat.NewFallback(primary,
		openaicompat.New(cfg.OpenAIAPIKey, cfg.OpenAIFallbackModel, cfg.OpenAIBaseURL,
			openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
			openaicompat.WithMaxTokens(cfg.ModelMaxTokens)), logger)
}
