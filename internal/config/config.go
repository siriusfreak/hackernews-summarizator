package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	TavilyAPIKey    string
	NebiusAPIKey    string
	NebiusModel     string
	JudgeModel      string
	FallbackModel   string
	NebiusBaseURL   string
	TelegramToken   string
	TelegramChatID  string
	DatabaseURL     string
	FetchInterval   time.Duration
	TopN            int
	MaxToolCalls    int
	SummaryLanguage string
	// Applied to every model call, not just the digest: a reasoning model with no
	// budget cap spends the whole completion on hidden thinking and returns an
	// empty answer, and it does that in the 5-minute feed just as readily.
	ReasoningEffort string
	ModelMaxTokens  int

	DigestEnabled   bool
	SiteBaseURL     string // public origin of the web UI, used in Telegram links
	TelegramIVRHash string // Instant View template hash; empty = plain links
	WebListenAddr   string
	DigestAt        string   // raw "HH:MM[,HH:MM...]" in DigestLocation
	DigestTimes     []string // parsed entries of DigestAt
	DigestLocation  *time.Location
	TelegraphToken  string
	TelegraphAuthor string
}

// ParseHHMM parses a "HH:MM" clock time.
func ParseHHMM(s string) (hour, minute int, err error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, 0, fmt.Errorf("want HH:MM, got %q", s)
	}
	return t.Hour(), t.Minute(), nil
}

func Load() (*Config, error) {
	cfg := &Config{
		TavilyAPIKey:    os.Getenv("TAVILY_API_KEY"),
		NebiusAPIKey:    os.Getenv("NEBIUS_API_KEY"),
		NebiusModel:     os.Getenv("NEBIUS_MODEL"),
		JudgeModel:      os.Getenv("JUDGE_MODEL"),
		NebiusBaseURL:   os.Getenv("NEBIUS_BASE_URL"),
		TelegramToken:   os.Getenv("TELEGRAM_TOKEN"),
		TelegramChatID:  os.Getenv("TELEGRAM_CHAT_ID"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		SummaryLanguage: os.Getenv("SUMMARY_LANGUAGE"),
	}

	if cfg.SummaryLanguage == "" {
		cfg.SummaryLanguage = "Russian"
	}
	if cfg.NebiusModel == "" {
		cfg.NebiusModel = "deepseek-ai/DeepSeek-V4-Flash-0731"
	}
	// Nebius drops models from the catalogue without notice and a model can hang
	// while still being listed, so generator, judge and fallback are deliberately
	// three different vendors.
	cfg.FallbackModel = os.Getenv("FALLBACK_MODEL")
	if _, ok := os.LookupEnv("FALLBACK_MODEL"); !ok {
		cfg.FallbackModel = "zai-org/GLM-5.3"
	}
	if cfg.JudgeModel == "" {
		cfg.JudgeModel = "MiniMaxAI/MiniMax-M3"
	}
	if cfg.NebiusBaseURL == "" {
		cfg.NebiusBaseURL = "https://api.studio.nebius.com/v1"
	}
	if cfg.DatabaseURL == "" {
		cfg.DatabaseURL = "postgres://postgres:postgres@localhost:5432/summarizator?sslmode=disable"
	}

	interval := os.Getenv("FETCH_INTERVAL")
	if interval == "" {
		cfg.FetchInterval = time.Hour
	} else {
		d, err := time.ParseDuration(interval)
		if err != nil {
			return nil, fmt.Errorf("invalid FETCH_INTERVAL: %w", err)
		}
		cfg.FetchInterval = d
	}

	topN := os.Getenv("TOP_N")
	if topN == "" {
		cfg.TopN = 10
	} else {
		n, err := strconv.Atoi(topN)
		if err != nil {
			return nil, fmt.Errorf("invalid TOP_N: %w", err)
		}
		cfg.TopN = n
	}

	maxTools := os.Getenv("MAX_TOOL_CALLS")
	if maxTools == "" {
		cfg.MaxToolCalls = 12
	} else {
		n, err := strconv.Atoi(maxTools)
		if err != nil {
			return nil, fmt.Errorf("invalid MAX_TOOL_CALLS: %w", err)
		}
		if n < 1 {
			return nil, fmt.Errorf("MAX_TOOL_CALLS must be >= 1")
		}
		cfg.MaxToolCalls = n
	}

	cfg.TelegraphToken = os.Getenv("TELEGRAPH_TOKEN")
	cfg.TelegraphAuthor = os.Getenv("TELEGRAPH_AUTHOR")
	if cfg.TelegraphAuthor == "" {
		cfg.TelegraphAuthor = "HN Digest"
	}

	cfg.SiteBaseURL = os.Getenv("SITE_BASE_URL")
	if cfg.SiteBaseURL == "" {
		cfg.SiteBaseURL = "https://digest.siriusfrk.ru"
	}
	cfg.TelegramIVRHash = os.Getenv("TELEGRAM_IV_RHASH")
	cfg.WebListenAddr = os.Getenv("WEB_LISTEN_ADDR")
	if cfg.WebListenAddr == "" {
		cfg.WebListenAddr = ":8080"
	}

	cfg.DigestEnabled = os.Getenv("DIGEST_ENABLED") != "false"

	// "low" keeps reasoning models from spending the whole completion budget on
	// hidden thinking; set to "" to omit the field for models that reject it.
	cfg.ReasoningEffort = os.Getenv("REASONING_EFFORT")
	if _, ok := os.LookupEnv("REASONING_EFFORT"); !ok {
		cfg.ReasoningEffort = "low"
	}

	cfg.ModelMaxTokens = 16000
	if v := os.Getenv("MODEL_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid MODEL_MAX_TOKENS: %q", v)
		}
		cfg.ModelMaxTokens = n
	}

	cfg.DigestAt = os.Getenv("DIGEST_AT")
	if cfg.DigestAt == "" {
		cfg.DigestAt = "06:00,20:00"
	}
	// DIGEST_AT holds one or more "HH:MM" times, comma-separated.
	for _, t := range strings.Split(cfg.DigestAt, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, _, err := ParseHHMM(t); err != nil {
			return nil, fmt.Errorf("invalid DIGEST_AT entry %q: %w", t, err)
		}
		cfg.DigestTimes = append(cfg.DigestTimes, t)
	}
	if len(cfg.DigestTimes) == 0 {
		return nil, fmt.Errorf("DIGEST_AT has no valid times: %q", cfg.DigestAt)
	}

	tz := os.Getenv("DIGEST_TZ")
	if tz == "" {
		tz = "Europe/Berlin"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid DIGEST_TZ %q: %w", tz, err)
	}
	cfg.DigestLocation = loc

	if cfg.TavilyAPIKey == "" {
		return nil, fmt.Errorf("TAVILY_API_KEY is required")
	}
	if cfg.NebiusAPIKey == "" {
		return nil, fmt.Errorf("NEBIUS_API_KEY is required")
	}
	if cfg.TelegramToken == "" {
		return nil, fmt.Errorf("TELEGRAM_TOKEN is required")
	}
	if cfg.TelegramChatID == "" {
		return nil, fmt.Errorf("TELEGRAM_CHAT_ID is required")
	}

	return cfg, nil
}
