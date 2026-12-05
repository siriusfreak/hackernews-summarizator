package config

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"hackernews-summarizator/internal/podcast/voices"
)

// TTS profiles, the values of TTS_PROFILE: which TTS model the podcast speaks
// with. Each has its own server, voices and QA thresholds
// (podcast.QAProfileFor), so switching models is this one setting.
const (
	// TTSProfileRussian is a Russian Qwen3-TTS 1.7B Base (with a stress
	// LoRA) that can clone a voice from a reference: host A speaks with the
	// server's preset voice albus865, host B with the embedded public-domain
	// reference ruls-2826, cloned per request.
	TTSProfileRussian = "ru"
	// TTSProfileGerman is Qwen3-TTS 0.6B CustomVoice with its built-in
	// speakers vivian and aiden. It cannot clone a reference.
	TTSProfileGerman = "de"
)

// ttsDefaults are each profile's voices, used when PODCAST_VOICES is unset.
// The server (TTS_BASE_URL) has no default: it is yours.
var ttsDefaults = map[string]struct{ voices string }{
	TTSProfileRussian: {"albus865," + voices.Prefix + "ruls-2826"},
	TTSProfileGerman:  {"vivian,aiden"},
}

type Config struct {
	TavilyAPIKey string
	// GitHubToken (GITHUB_TOKEN, optional) raises the GitHub API's limit from
	// 60 requests an hour to 5 000. A link to a repository is read through
	// the API (8–10 requests); without the quota it falls back to the page.
	GitHubToken string
	// LLMProvider is LLM_PROVIDER: ProviderAnthropic, a preset name or
	// ProviderCustom (llm.go). The OpenAI* fields are an OpenAI-compatible
	// provider's settings, the Claude* fields Anthropic's.
	LLMProvider         string
	OpenAIAPIKey        string
	OpenAIModel         string
	OpenAIJudgeModel    string
	OpenAIFallbackModel string
	OpenAIBaseURL       string
	// OpenAIMaxCompletionTokens sends MODEL_MAX_TOKENS as
	// max_completion_tokens (OpenAI's current models refuse max_tokens);
	// LLM_MAX_TOKENS_FIELD, default by provider.
	OpenAIMaxCompletionTokens bool
	// OpenAIJudgeEffort and OpenAIFallbackEffort (LLM_JUDGE_EFFORT,
	// LLM_FALLBACK_EFFORT) replace ReasoningEffort for those models: one
	// provider's models may accept different values (a writer that calls
	// tools only with "none", a judge that rejects "none").
	OpenAIJudgeEffort    string
	OpenAIFallbackEffort string
	// openAIKeyOptional: a local server (ollama, vllm, ...) needs no key.
	openAIKeyOptional bool
	TelegramToken     string
	TelegramChatID    string
	DatabaseURL       string
	FetchInterval     time.Duration
	TopN              int
	MaxToolCalls      int
	SummaryLanguage   string
	// ReasoningEffort (LLM_EFFORT) is sent as reasoning_effort on every call
	// to an OpenAI-compatible provider; "" leaves it out, for models that
	// reject it. A reasoning model with no cap can spend the whole completion
	// on hidden thinking and answer with nothing.
	ReasoningEffort string
	ModelMaxTokens  int

	// AnthropicAPIKey is set when the provider is Claude (UsesClaude).
	AnthropicAPIKey string
	// ClaudeModel writes (the feed, the reports, the deep dives, the podcast
	// script), ClaudeJudgeModel checks, ClaudeFallbackModel takes over on
	// errors ("" turns it off). A fallback equal to the model it backs is not
	// wrapped (the judge's, by default).
	ClaudeModel         string
	ClaudeJudgeModel    string
	ClaudeFallbackModel string
	// ClaudeEffort is output_config.effort for every Claude call, the
	// counterpart of ReasoningEffort. Claude has no "none": thinking is
	// adaptive (never sent as disabled: Sonnet 5.5 answers that with a 400),
	// and the effort sets how much of it there is.
	ClaudeEffort string

	DigestEnabled   bool
	SiteBaseURL     string // public origin of the web UI, used in Telegram links
	TelegramIVRHash string // Instant View template hash; empty = plain links
	WebListenAddr   string
	DigestAt        string   // raw "HH:MM[,HH:MM...]" in DigestLocation
	DigestTimes     []string // parsed entries of DigestAt
	DigestLocation  *time.Location
	// ReportTimes are the "HH:MM" times (in DigestLocation) of the feed
	// report: one channel post listing the stories summarized since the last
	// one. Empty (REPORT_AT unset) keeps a post per story as it comes.
	ReportTimes []string

	// Sources are the source groups the feed reads (SOURCES, comma-separated):
	// hackernews, lobsters, hfpapers, lemmy, net4people, feeds. Default
	// hackernews alone.
	Sources []string
	// HNMinPoints > 0 reads Hacker News as "stories of the last day with that
	// many points" (Algolia) instead of the top TOP_N of the front page.
	HNMinPoints      int
	LobstersMinScore int
	HFMinUpvotes     int
	// LemmyCommunities is "name@instance:minScore,..." read through
	// LemmyInstance.
	LemmyCommunities string
	LemmyInstance    string
	// GHTrending is the trending pages read and the stars of the day a
	// repository needs on each: "all:300,go:30" (GH_TRENDING).
	GHTrending string
	// ReportPodcast gives every feed report an episode (REPORT_PODCAST,
	// default on; needs PODCAST_ENABLED).
	ReportPodcast bool
	// FeedsFile replaces the built-in feed list (internal/source/feed/feeds.json).
	FeedsFile       string
	TelegraphToken  string
	TelegraphAuthor string

	// Podcast: a two-host audio episode rendered from each digest and posted
	// as a reply to its channel announcement.
	PodcastEnabled bool
	// TTSProfile picks the TTS model (TTSProfileRussian or TTSProfileGerman):
	// its QA thresholds and the defaults of TTSBaseURL and PodcastVoices. It
	// is explicit on purpose: guessing the model from the URL would break on
	// the first port-forward or renamed service.
	TTSProfile string
	TTSBaseURL string
	// TTSLanguage is the English language name Qwen3-TTS expects: it accepts
	// "Russian" but answers 400 to "ru".
	TTSLanguage string
	// WhisperBaseURL enables the transcription check of every synthesized
	// chunk; "" turns the check off (the podcast still renders).
	WhisperBaseURL string
	WhisperModel   string
	PodcastDir     string
	// PodcastVoices are the TTS voices, [0] host A (female), [1] host B
	// (male): a voice the server offers ("albus865") or "ref:<name>", a
	// reference recording embedded in the binary (package voices).
	PodcastVoices   [2]string
	PodcastHosts    [2]string // spoken host names, same order as PodcastVoices
	PodcastShowName string
	// PodcastLookback bounds which digests get a podcast, so switching the
	// feature on does not back-fill the whole archive into the channel.
	PodcastLookback time.Duration
	// PodcastReasoningEffort (PODCAST_REASONING_EFFORT) replaces LLM_EFFORT
	// for the podcast script writer's primary model on an OpenAI-compatible
	// provider: a reasoning model writes lines faster and more reliably with
	// less of it ("none" where the model accepts it). The writer's fallback
	// keeps LLM_EFFORT. On Claude the writer uses ClaudeEffort.
	PodcastReasoningEffort string

	// Research: a deep dive into one story, with its podcast, that anyone
	// may request from the button under the story's channel post or on its
	// page on the site. Each costs about as much as a daily digest and its
	// episode, hence the caps.
	ResearchEnabled bool
	// ResearchDailyLimit caps the requests in any 24 hours, from anyone.
	ResearchDailyLimit int
	// ResearchUserDailyLimit caps one Telegram user's requests in any 24
	// hours, so one person cannot use up the day's budget.
	ResearchUserDailyLimit int
	// ResearchSiteDailyLimit caps the requests made from the site in any 24
	// hours, inside ResearchDailyLimit. The site's POST is anonymous, so
	// without it anyone could spend the whole budget the channel's readers
	// share.
	ResearchSiteDailyLimit int
}

// ParseHHMM parses a "HH:MM" clock time.
// KnownSources are the values SOURCES may list.
var KnownSources = []string{"hackernews", "lobsters", "hfpapers", "lemmy", "net4people", "ghtrending", "feeds"}

func parseSources(cfg *Config) error {
	raw := os.Getenv("SOURCES")
	if strings.TrimSpace(raw) == "" {
		raw = "hackernews"
	}
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !slices.Contains(KnownSources, s) {
			return fmt.Errorf("SOURCES: unknown source %q (known: %s)", s, strings.Join(KnownSources, ", "))
		}
		if !slices.Contains(cfg.Sources, s) {
			cfg.Sources = append(cfg.Sources, s)
		}
	}
	ints := []struct {
		name string
		dst  *int
		def  int
	}{
		{"HN_MIN_POINTS", &cfg.HNMinPoints, 0},
		{"LOBSTERS_MIN_SCORE", &cfg.LobstersMinScore, 25},
		{"HF_MIN_UPVOTES", &cfg.HFMinUpvotes, 30},
	}
	for _, v := range ints {
		*v.dst = v.def
		if raw := os.Getenv(v.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				return fmt.Errorf("invalid %s %q: want a whole number >= 0", v.name, raw)
			}
			*v.dst = n
		}
	}
	cfg.LemmyInstance = os.Getenv("LEMMY_INSTANCE")
	if cfg.LemmyInstance == "" {
		cfg.LemmyInstance = "https://lemmy.world"
	}
	cfg.LemmyCommunities = os.Getenv("LEMMY_COMMUNITIES")
	if cfg.LemmyCommunities == "" {
		cfg.LemmyCommunities = "selfhosted@lemmy.world:100,localllama@sh.itjust.works:40,homeassistant@lemmy.world:50"
	}
	cfg.FeedsFile = os.Getenv("FEEDS_FILE")
	cfg.ReportPodcast = os.Getenv("REPORT_PODCAST") != "false"
	cfg.GHTrending = os.Getenv("GH_TRENDING")
	if cfg.GHTrending == "" {
		cfg.GHTrending = "all:300,go:30,rust:40,python:100"
	}
	return nil
}

// parseTimes splits a comma-separated list of "HH:MM" times; blank entries
// are skipped, so "" is an empty list.
func parseTimes(name, raw string) ([]string, error) {
	var out []string
	for _, t := range strings.Split(raw, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, _, err := ParseHHMM(t); err != nil {
			return nil, fmt.Errorf("invalid %s entry %q: %w", name, t, err)
		}
		out = append(out, t)
	}
	return out, nil
}

func ParseHHMM(s string) (hour, minute int, err error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, 0, fmt.Errorf("want HH:MM, got %q", s)
	}
	return t.Hour(), t.Minute(), nil
}

// UsesClaude reports whether the models are Claude's (LLM_PROVIDER=anthropic);
// otherwise they are an OpenAI-compatible provider's.
func (c *Config) UsesClaude() bool { return c.LLMProvider == ProviderAnthropic }

// ModelNames are the models in use, for the log: the one that writes, the
// judge, and the fallback behind both ("" for none).
func (c *Config) ModelNames() (model, judge, fallback string) {
	if c.UsesClaude() {
		return c.ClaudeModel, c.ClaudeJudgeModel, c.ClaudeFallbackModel
	}
	return c.OpenAIModel, c.OpenAIJudgeModel, c.OpenAIFallbackModel
}

// requireModelKey fails without a key for either provider.
func (c *Config) requireModelKey() error {
	switch {
	case c.LLMProvider == "":
		return fmt.Errorf("LLM_PROVIDER is required: one of %s", strings.Join(Providers(), ", "))
	case c.UsesClaude() && c.AnthropicAPIKey == "":
		return fmt.Errorf("LLM_API_KEY (or ANTHROPIC_API_KEY) is required for LLM_PROVIDER=anthropic")
	case !c.UsesClaude() && c.OpenAIAPIKey == "" && !c.openAIKeyOptional:
		return fmt.Errorf("LLM_API_KEY is required for LLM_PROVIDER=%s", c.LLMProvider)
	}
	return nil
}

// Load reads the configuration of the long-running service and requires every
// secret it needs to run.
func Load() (*Config, error) {
	cfg, err := parse()
	if err != nil {
		return nil, err
	}
	if cfg.TavilyAPIKey == "" {
		return nil, fmt.Errorf("TAVILY_API_KEY is required")
	}
	if err := cfg.requireModelKey(); err != nil {
		return nil, err
	}
	if cfg.TelegramToken == "" {
		return nil, fmt.Errorf("TELEGRAM_TOKEN is required")
	}
	if cfg.TelegramChatID == "" {
		return nil, fmt.Errorf("TELEGRAM_CHAT_ID is required")
	}
	return cfg, nil
}

// LoadForTools reads the same configuration for local tools such as
// cmd/podcastdry, which call the model but never post to Telegram or search
// the web: requiring TELEGRAM_* and TAVILY_API_KEY there would only force
// people to paste production secrets into a dry run.
func LoadForTools() (*Config, error) {
	cfg, err := parse()
	if err != nil {
		return nil, err
	}
	if err := cfg.requireModelKey(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadForRender reads the configuration for a tool that only renders audio
// from a script it is given (cmd/podcastdry -script): no model is called and
// nothing is posted, so no secret is required.
func LoadForRender() (*Config, error) {
	return parse()
}

// parse reads and validates every setting without enforcing which secrets
// are present; that depends on the caller.
func parse() (*Config, error) {
	cfg := &Config{
		TavilyAPIKey:    os.Getenv("TAVILY_API_KEY"),
		GitHubToken:     strings.TrimSpace(os.Getenv("GITHUB_TOKEN")),
		TelegramToken:   os.Getenv("TELEGRAM_TOKEN"),
		TelegramChatID:  os.Getenv("TELEGRAM_CHAT_ID"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		SummaryLanguage: os.Getenv("SUMMARY_LANGUAGE"),
	}

	if cfg.SummaryLanguage == "" {
		cfg.SummaryLanguage = "Russian"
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
		cfg.SiteBaseURL = "http://localhost:8080"
	}
	cfg.TelegramIVRHash = os.Getenv("TELEGRAM_IV_RHASH")
	cfg.WebListenAddr = os.Getenv("WEB_LISTEN_ADDR")
	if cfg.WebListenAddr == "" {
		cfg.WebListenAddr = ":8080"
	}

	cfg.DigestEnabled = os.Getenv("DIGEST_ENABLED") != "false"

	cfg.ModelMaxTokens = 16000
	if v := os.Getenv("MODEL_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid MODEL_MAX_TOKENS: %q", v)
		}
		cfg.ModelMaxTokens = n
	}

	if err := parseLLM(cfg); err != nil {
		return nil, err
	}

	cfg.DigestAt = os.Getenv("DIGEST_AT")
	if cfg.DigestAt == "" {
		cfg.DigestAt = "06:00,20:00"
	}
	digestTimes, err := parseTimes("DIGEST_AT", cfg.DigestAt)
	if err != nil {
		return nil, err
	}
	cfg.DigestTimes = digestTimes
	if len(cfg.DigestTimes) == 0 {
		return nil, fmt.Errorf("DIGEST_AT has no valid times: %q", cfg.DigestAt)
	}
	reportTimes, err := parseTimes("REPORT_AT", os.Getenv("REPORT_AT"))
	if err != nil {
		return nil, err
	}
	cfg.ReportTimes = reportTimes
	if err := parseSources(cfg); err != nil {
		return nil, err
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

	if err := parsePodcast(cfg); err != nil {
		return nil, err
	}
	if err := parseResearch(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

func parseResearch(cfg *Config) error {
	if v := strings.TrimSpace(os.Getenv("RESEARCH_ENABLED")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid RESEARCH_ENABLED %q: want true or false", v)
		}
		cfg.ResearchEnabled = enabled
	}
	var err error
	if cfg.ResearchDailyLimit, err = positiveInt("RESEARCH_DAILY_LIMIT", 10); err != nil {
		return err
	}
	if cfg.ResearchUserDailyLimit, err = positiveInt("RESEARCH_USER_DAILY_LIMIT", 3); err != nil {
		return err
	}
	if cfg.ResearchSiteDailyLimit, err = positiveInt("RESEARCH_SITE_DAILY_LIMIT", 4); err != nil {
		return err
	}
	return nil
}

// positiveInt reads key as an integer >= 1, or def when it is unset or blank.
// Zero is refused rather than read as "no limit": switching the feature off
// is RESEARCH_ENABLED's job, and an unlimited cap would be one typo away.
func positiveInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid %s %q: want a whole number of at least 1", key, v)
	}
	return n, nil
}

func parsePodcast(cfg *Config) error {
	if v := os.Getenv("PODCAST_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid PODCAST_ENABLED %q: want true or false", v)
		}
		cfg.PodcastEnabled = enabled
	}

	cfg.TTSProfile = strings.ToLower(envOr("TTS_PROFILE", TTSProfileRussian))
	defaults, ok := ttsDefaults[cfg.TTSProfile]
	if !ok {
		return fmt.Errorf("invalid TTS_PROFILE %q: want %q (native Russian model) or %q (German-tuned CustomVoice)",
			cfg.TTSProfile, TTSProfileRussian, TTSProfileGerman)
	}
	cfg.TTSBaseURL = strings.TrimSpace(os.Getenv("TTS_BASE_URL"))
	if cfg.PodcastEnabled && cfg.TTSBaseURL == "" {
		return fmt.Errorf("TTS_BASE_URL is required with PODCAST_ENABLED=true: an OpenAI-compatible /audio/speech server (see README)")
	}

	// The spoken language follows the article's language unless set, but the
	// TTS server wants its own spelling of it.
	cfg.TTSLanguage = ttsLanguage(envOr("TTS_LANGUAGE", cfg.SummaryLanguage))

	// Optional: an OpenAI-compatible /audio/transcriptions server that
	// listens to every rendered line and has the bad ones re-rendered.
	cfg.WhisperBaseURL = strings.TrimSpace(os.Getenv("WHISPER_BASE_URL"))
	cfg.WhisperModel = envOr("WHISPER_MODEL", "deepdml/faster-whisper-large-v3-turbo-ct2")

	cfg.PodcastDir = envOr("PODCAST_DIR", "/data/podcasts")

	var err error
	if cfg.PodcastVoices, err = pair("PODCAST_VOICES", envOr("PODCAST_VOICES", defaults.voices)); err != nil {
		return err
	}
	if err := checkVoices(cfg.TTSProfile, cfg.PodcastVoices); err != nil {
		return err
	}
	if cfg.PodcastHosts, err = pair("PODCAST_HOSTS", envOr("PODCAST_HOSTS", "Марина,Олег")); err != nil {
		return err
	}
	cfg.PodcastShowName = envOr("PODCAST_SHOW_NAME", "Дайджест Хакер Ньюс")

	cfg.PodcastLookback = 12 * time.Hour
	if v := os.Getenv("PODCAST_LOOKBACK"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("invalid PODCAST_LOOKBACK %q: want a positive duration like 12h", v)
		}
		cfg.PodcastLookback = d
	}

	// "" leaves the field out, as LLM_EFFORT does.
	cfg.PodcastReasoningEffort = os.Getenv("PODCAST_REASONING_EFFORT")
	return nil
}

// envOr returns the trimmed value of key, or def when it is unset or blank.
func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// pair parses "a,b" into exactly two non-empty, trimmed entries: the podcast
// has exactly two hosts, and a silently missing one would only surface as a
// TTS 400 in the middle of a render.
func pair(name, raw string) ([2]string, error) {
	parts := strings.Split(raw, ",")
	if len(parts) != 2 {
		return [2]string{}, fmt.Errorf("invalid %s %q: want exactly two comma-separated entries", name, raw)
	}
	var out [2]string
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
		if out[i] == "" {
			return [2]string{}, fmt.Errorf("invalid %s %q: entry %d is empty", name, raw, i+1)
		}
	}
	return out, nil
}

// checkVoices fails at startup on a voice the render could only meet as an
// error on every chunk: a reference that is not embedded, or a reference on a
// model that cannot clone one. Server voices are checked against the server
// by the renderer's preflight.
func checkVoices(profile string, entries [2]string) error {
	for _, e := range entries {
		v, err := voices.Parse(e)
		if err != nil {
			return fmt.Errorf("invalid PODCAST_VOICES entry %q: %w", e, err)
		}
		if v.Ref != nil && profile != TTSProfileRussian {
			return fmt.Errorf("invalid PODCAST_VOICES entry %q: TTS_PROFILE %q has only built-in voices; reference voices need %q",
				e, profile, TTSProfileRussian)
		}
	}
	return nil
}

// ttsLanguage maps the ways people write Russian to the one spelling the TTS
// server accepts. Anything else passes through (trimmed: the server rejects
// even a trailing space), since other languages have no alias to fix.
func ttsLanguage(lang string) string {
	lang = strings.TrimSpace(lang)
	switch strings.ToLower(lang) {
	case "ru", "rus", "russian", "ru-ru", "русский":
		return "Russian"
	}
	return lang
}
