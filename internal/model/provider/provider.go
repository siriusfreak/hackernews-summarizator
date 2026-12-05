// Package provider builds the service's language models from the
// configuration: Claude through Anthropic's API, or any OpenAI-compatible
// endpoint (LLM_PROVIDER, config.UsesClaude). The service and the dry-run
// commands share it, so a dry run calls exactly what production would.
package provider

import (
	"log/slog"

	"github.com/anthropics/anthropic-sdk-go/option"
	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/model/claude"
	"hackernews-summarizator/internal/model/openaicompat"
)

// claudeOptions reach every Claude client; tests point them at a fake API.
var claudeOptions []option.RequestOption

// Generator is the model that writes the feed summaries, the digest, the
// deep dives and the podcast script (LLM_MODEL), with the
// fallback behind it.
func Generator(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	id, _, _ := cfg.ModelNames()
	return WithFallback(cfg, id, logger)
}

// Judge checks what the generator wrote (LLM_JUDGE_MODEL),
// with the same fallback, which is skipped when it is the judge itself.
func Judge(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	_, id, _ := cfg.ModelNames()
	return WithFallback(cfg, id, logger)
}

// WithFallback is model id with the configured fallback model behind it: the
// pipeline stays alive when a model is missing, rejects the request, refuses
// or answers with nothing.
func WithFallback(cfg *config.Config, id string, logger *slog.Logger) adkmodel.LLM {
	_, _, fallback := cfg.ModelNames()
	primary := New(cfg, id)
	if fallback == "" {
		return primary
	}
	return openaicompat.NewFallback(primary, New(cfg, fallback), logger)
}

// New is one model of the configured provider with the global effort
// (LLM_EFFORT) and MODEL_MAX_TOKENS.
func New(cfg *config.Config, id string) adkmodel.LLM {
	if cfg.UsesClaude() {
		return claude.New(cfg.AnthropicAPIKey, id,
			claude.WithEffort(cfg.ClaudeEffort),
			claude.WithMaxTokens(cfg.ModelMaxTokens),
			claude.WithRequestOptions(claudeOptions...))
	}
	return openaicompat.New(cfg.OpenAIAPIKey, id, cfg.OpenAIBaseURL,
		openaicompat.WithReasoningEffort(cfg.EffortFor(id)),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
		openaicompat.WithMaxCompletionTokens(cfg.OpenAIMaxCompletionTokens))
}
