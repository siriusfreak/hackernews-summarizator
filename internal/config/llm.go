package config

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
)

// ProviderAnthropic is Claude through Anthropic's own Messages API. Every
// other provider is reached through its OpenAI-compatible Chat Completions
// endpoint.
const ProviderAnthropic = "anthropic"

// ProviderCustom is any OpenAI-compatible endpoint not in the presets:
// LLM_BASE_URL is required, LLM_API_KEY is optional.
const ProviderCustom = "openai-compatible"

// preset is an OpenAI-compatible provider: where its API is and whether it
// needs a key (a local server does not).
type preset struct {
	baseURL string
	local   bool
	// completionTokens: the API wants max_completion_tokens, not max_tokens.
	completionTokens bool
}

// presets are the OpenAI-compatible providers known by name. The models are
// not preset: they change too fast to hard-code, so LLM_MODEL is required
// (see deploy/providers/ for current examples).
var presets = map[string]preset{
	"openai":     {baseURL: "https://api.openai.com/v1", completionTokens: true},
	"gemini":     {baseURL: "https://generativelanguage.googleapis.com/v1beta/openai"},
	"xai":        {baseURL: "https://api.x.ai/v1"},
	"deepseek":   {baseURL: "https://api.deepseek.com"},
	"mistral":    {baseURL: "https://api.mistral.ai/v1"},
	"groq":       {baseURL: "https://api.groq.com/openai/v1"},
	"together":   {baseURL: "https://api.together.xyz/v1"},
	"fireworks":  {baseURL: "https://api.fireworks.ai/inference/v1"},
	"openrouter": {baseURL: "https://openrouter.ai/api/v1"},
	"cerebras":   {baseURL: "https://api.cerebras.ai/v1"},
	"nebius":     {baseURL: "https://api.tokenfactory.nebius.com/v1"},
	"ollama":     {baseURL: "http://localhost:11434/v1", local: true},
	"vllm":       {baseURL: "http://localhost:8000/v1", local: true},
	"lmstudio":   {baseURL: "http://localhost:1234/v1", local: true},
}

// Providers lists every LLM_PROVIDER value, for the error message and docs.
func Providers() []string {
	out := []string{ProviderAnthropic, ProviderCustom}
	for name := range presets {
		out = append(out, name)
	}
	sort.Strings(out[2:])
	return out
}

// parseLLM reads the model settings:
//
//	LLM_PROVIDER        anthropic, a preset (openai, gemini, ...) or openai-compatible
//	LLM_API_KEY         the provider's key (optional for local servers)
//	LLM_BASE_URL        overrides the preset's endpoint; required for openai-compatible
//	LLM_MODEL           the model that writes (summaries, reports, podcast scripts)
//	LLM_JUDGE_MODEL     the model that checks them (default LLM_MODEL)
//	LLM_FALLBACK_MODEL  takes over on errors and refusals ("" = none)
//	LLM_EFFORT          Claude's output_config.effort, or reasoning_effort on
//	                    an OpenAI-compatible endpoint ("" = not sent)
//	LLM_JUDGE_EFFORT, LLM_FALLBACK_EFFORT  the same for the judge and the
//	                    fallback, when they need another value (default LLM_EFFORT)
//	LLM_MAX_TOKENS_FIELD  max_tokens or max_completion_tokens (default by provider)
//
// Without LLM_PROVIDER the older Anthropic-only settings still work:
// ANTHROPIC_API_KEY with CLAUDE_MODEL, CLAUDE_JUDGE_MODEL,
// CLAUDE_FALLBACK_MODEL and CLAUDE_EFFORT.
func parseLLM(cfg *Config) error {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER")))
	if provider == "" && strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != "" {
		provider = ProviderAnthropic
	}
	cfg.LLMProvider = provider
	switch provider {
	case "":
		return nil // requireModelKey says what is missing, for the commands that need a model
	case ProviderAnthropic:
		return parseAnthropic(cfg)
	}

	p, known := presets[provider]
	if !known && provider != ProviderCustom {
		return fmt.Errorf("unknown LLM_PROVIDER %q: want one of %s", provider, strings.Join(Providers(), ", "))
	}
	cfg.OpenAIAPIKey = strings.TrimSpace(os.Getenv("LLM_API_KEY"))
	cfg.OpenAIBaseURL = strings.TrimRight(envOr("LLM_BASE_URL", p.baseURL), "/")
	if cfg.OpenAIBaseURL == "" {
		return fmt.Errorf("LLM_BASE_URL is required for LLM_PROVIDER=%s", ProviderCustom)
	}
	cfg.openAIKeyOptional = p.local || provider == ProviderCustom
	cfg.OpenAIModel = strings.TrimSpace(os.Getenv("LLM_MODEL"))
	if cfg.OpenAIModel == "" {
		return fmt.Errorf("LLM_MODEL is required for LLM_PROVIDER=%s (examples: deploy/providers/%s.env)", provider, provider)
	}
	cfg.OpenAIJudgeModel = envOr("LLM_JUDGE_MODEL", cfg.OpenAIModel)
	cfg.OpenAIFallbackModel = strings.TrimSpace(os.Getenv("LLM_FALLBACK_MODEL"))
	cfg.ReasoningEffort = strings.ToLower(strings.TrimSpace(os.Getenv("LLM_EFFORT")))
	cfg.OpenAIJudgeEffort = strings.ToLower(envOrSet("LLM_JUDGE_EFFORT", cfg.ReasoningEffort))
	cfg.OpenAIFallbackEffort = strings.ToLower(envOrSet("LLM_FALLBACK_EFFORT", cfg.ReasoningEffort))
	switch field := strings.TrimSpace(os.Getenv("LLM_MAX_TOKENS_FIELD")); field {
	case "":
		cfg.OpenAIMaxCompletionTokens = p.completionTokens
	case "max_tokens", "max_completion_tokens":
		cfg.OpenAIMaxCompletionTokens = field == "max_completion_tokens"
	default:
		return fmt.Errorf("invalid LLM_MAX_TOKENS_FIELD %q: want max_tokens or max_completion_tokens", field)
	}
	return nil
}

// envOrSet is the trimmed value of key when it is set at all (so "" can
// clear a default), def otherwise.
func envOrSet(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(v)
	}
	return def
}

// EffortFor is the effort to send with model: on an OpenAI-compatible
// provider the judge and the fallback may have their own; the writer's
// wins when one model has two roles.
func (c *Config) EffortFor(model string) string {
	switch {
	case c.UsesClaude():
		return c.ClaudeEffort
	case model == c.OpenAIModel:
		return c.ReasoningEffort
	case model == c.OpenAIJudgeModel:
		return c.OpenAIJudgeEffort
	case model == c.OpenAIFallbackModel:
		return c.OpenAIFallbackEffort
	}
	return c.ReasoningEffort
}

// claudeEfforts are the values output_config.effort accepts.
var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// parseAnthropic reads Claude's settings, LLM_* first, then the older
// CLAUDE_* names.
func parseAnthropic(cfg *Config) error {
	cfg.AnthropicAPIKey = envOr("LLM_API_KEY", strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")))
	cfg.ClaudeModel = envOr("LLM_MODEL", envOr("CLAUDE_MODEL", "claude-haiku-5-5"))
	cfg.ClaudeJudgeModel = envOr("LLM_JUDGE_MODEL", envOr("CLAUDE_JUDGE_MODEL", "claude-sonnet-5-5"))
	cfg.ClaudeFallbackModel = "claude-sonnet-5-5"
	for _, key := range []string{"LLM_FALLBACK_MODEL", "CLAUDE_FALLBACK_MODEL"} {
		if v, ok := os.LookupEnv(key); ok { // set to "" to run without a fallback
			cfg.ClaudeFallbackModel = strings.TrimSpace(v)
			break
		}
	}
	cfg.ClaudeEffort = strings.ToLower(envOr("LLM_EFFORT", envOr("CLAUDE_EFFORT", "low")))
	if !slices.Contains(claudeEfforts, cfg.ClaudeEffort) {
		return fmt.Errorf("invalid LLM_EFFORT %q for Claude: want one of %s", cfg.ClaudeEffort, strings.Join(claudeEfforts, ", "))
	}
	return nil
}
