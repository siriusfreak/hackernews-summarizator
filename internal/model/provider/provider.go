// Package provider builds the service's language models from the
// configuration: Claude when ANTHROPIC_API_KEY is set, Token Factory
// otherwise (config.UsesClaude). The service and the dry-run commands share
// it, so a dry run calls exactly what production would.
package provider

import (
	"log/slog"

	"github.com/anthropics/anthropic-sdk-go/option"
	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/model/claude"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/summarizer"
	claudesum "hackernews-summarizator/internal/summarizer/claude"
	"hackernews-summarizator/internal/summarizer/nebius"
)

// claudeOptions reach every Claude client; tests point them at a fake API.
var claudeOptions []option.RequestOption

// Generator is the model that writes the feed summaries, the digest, the
// deep dives and the podcast script (CLAUDE_MODEL or NEBIUS_MODEL), with the
// fallback behind it.
func Generator(cfg *config.Config, logger *slog.Logger) adkmodel.LLM {
	id, _, _ := cfg.ModelNames()
	return WithFallback(cfg, id, logger)
}

// Judge checks what the generator wrote (CLAUDE_JUDGE_MODEL or JUDGE_MODEL),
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
// (CLAUDE_EFFORT or REASONING_EFFORT) and MODEL_MAX_TOKENS.
func New(cfg *config.Config, id string) adkmodel.LLM {
	if cfg.UsesClaude() {
		return claude.New(cfg.AnthropicAPIKey, id,
			claude.WithEffort(cfg.ClaudeEffort),
			claude.WithMaxTokens(cfg.ModelMaxTokens),
			claude.WithRequestOptions(claudeOptions...))
	}
	return openaicompat.New(cfg.NebiusAPIKey, id, cfg.NebiusBaseURL,
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens))
}

// Direct is the one-request summarizer (no tools, no judge) of the
// configured provider.
func Direct(cfg *config.Config) summarizer.Summarizer {
	if cfg.UsesClaude() {
		return claudesum.NewClient(cfg.AnthropicAPIKey, cfg.ClaudeModel, cfg.ClaudeEffort, cfg.SummaryLanguage, claudeOptions...)
	}
	return nebius.NewClient(cfg.NebiusAPIKey, cfg.NebiusModel, cfg.NebiusBaseURL, cfg.SummaryLanguage)
}
