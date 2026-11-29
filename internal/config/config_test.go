package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

// configKeys is every variable the parser reads, so each test starts from a
// clean environment regardless of what the developer's shell exports.
var configKeys = []string{
	"TAVILY_API_KEY", "NEBIUS_API_KEY", "NEBIUS_MODEL", "JUDGE_MODEL", "FALLBACK_MODEL",
	"NEBIUS_BASE_URL", "TELEGRAM_TOKEN", "TELEGRAM_CHAT_ID", "DATABASE_URL", "SUMMARY_LANGUAGE",
	"FETCH_INTERVAL", "TOP_N", "MAX_TOOL_CALLS", "TELEGRAPH_TOKEN", "TELEGRAPH_AUTHOR",
	"SITE_BASE_URL", "TELEGRAM_IV_RHASH", "WEB_LISTEN_ADDR", "DIGEST_ENABLED", "REASONING_EFFORT",
	"MODEL_MAX_TOKENS", "DIGEST_AT", "DIGEST_TZ", "REPORT_AT", "SOURCES", "HN_MIN_POINTS", "LOBSTERS_MIN_SCORE", "HF_MIN_UPVOTES", "LEMMY_COMMUNITIES", "LEMMY_INSTANCE", "FEEDS_FILE",
	"PODCAST_ENABLED", "TTS_PROFILE", "TTS_BASE_URL", "TTS_LANGUAGE", "WHISPER_BASE_URL", "WHISPER_MODEL",
	"PODCAST_DIR", "PODCAST_VOICES", "PODCAST_HOSTS", "PODCAST_SHOW_NAME", "PODCAST_LOOKBACK",
	"PODCAST_REASONING_EFFORT",
	"RESEARCH_ENABLED", "RESEARCH_DAILY_LIMIT", "RESEARCH_USER_DAILY_LIMIT", "RESEARCH_SITE_DAILY_LIMIT",
	"ANTHROPIC_API_KEY", "CLAUDE_MODEL", "CLAUDE_JUDGE_MODEL", "CLAUDE_FALLBACK_MODEL", "CLAUDE_EFFORT",
}

// setEnv clears every config variable, then sets env. t.Setenv records the
// original values, so the process environment is restored after the test.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range configKeys {
		t.Setenv(k, "") // registers restore
		os.Unsetenv(k)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

var serviceSecrets = map[string]string{
	"TAVILY_API_KEY":   "tvly",
	"NEBIUS_API_KEY":   "neb",
	"TELEGRAM_TOKEN":   "tok",
	"TELEGRAM_CHAT_ID": "-100",
}

func with(base map[string]string, extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestPodcastDefaults(t *testing.T) {
	setEnv(t, serviceSecrets)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := podcastSettings{
		Enabled:     false,
		TTSProfile:  "ru",
		TTSBaseURL:  "http://qwen3-tts-ru.qwen3-tts-ru.svc.cluster.local:8000/v1",
		TTSLanguage: "Russian",
		WhisperURL:  "http://whisper.whisper.svc.cluster.local:8000/v1",
		WhisperMod:  "deepdml/faster-whisper-large-v3-turbo-ct2",
		Dir:         "/data/podcasts",
		Voices:      [2]string{"albus865", "ref:ruls-2826"},
		Hosts:       [2]string{"Марина", "Олег"},
		Show:        "Дайджест Хакер Ньюс",
		Lookback:    12 * time.Hour,
		Effort:      "none",
	}
	if got := podcastPart(cfg); got != want {
		t.Errorf("podcast defaults:\n got %+v\nwant %+v", got, want)
	}
}

// TTS_PROFILE switches the model, and with it the server and voices left
// unset; whatever is set explicitly stays.
func TestTTSProfiles(t *testing.T) {
	cases := []struct {
		name                 string
		env                  map[string]string
		profile, url, v0, v1 string
	}{
		{"default is the Russian model", nil,
			"ru", "http://qwen3-tts-ru.qwen3-tts-ru.svc.cluster.local:8000/v1", "albus865", "ref:ruls-2826"},
		{"German model", map[string]string{"TTS_PROFILE": "de"},
			"de", "http://qwen3-tts.qwen3-tts.svc.cluster.local:8000/v1", "vivian", "aiden"},
		{"profile is trimmed and case-insensitive", map[string]string{"TTS_PROFILE": " RU "},
			"ru", "http://qwen3-tts-ru.qwen3-tts-ru.svc.cluster.local:8000/v1", "albus865", "ref:ruls-2826"},
		{"explicit server and voices win over the profile's", map[string]string{
			"TTS_PROFILE": "ru", "TTS_BASE_URL": "https://tts-ru.i.siriusfrk.me/v1", "PODCAST_VOICES": "ref:ruls-2826, albus865"},
			"ru", "https://tts-ru.i.siriusfrk.me/v1", "ref:ruls-2826", "albus865"},
		{"the URL does not pick the profile", map[string]string{"TTS_BASE_URL": "http://qwen3-tts.qwen3-tts.svc.cluster.local:8000/v1"},
			"ru", "http://qwen3-tts.qwen3-tts.svc.cluster.local:8000/v1", "albus865", "ref:ruls-2826"},
		{"server voices work on either profile", map[string]string{"TTS_PROFILE": "de", "PODCAST_VOICES": "serena,ryan"},
			"de", "http://qwen3-tts.qwen3-tts.svc.cluster.local:8000/v1", "serena", "ryan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, with(serviceSecrets, tc.env))
			c, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			expect(t, c.TTSProfile, tc.profile)
			expect(t, c.TTSBaseURL, tc.url)
			expect(t, c.PodcastVoices, [2]string{tc.v0, tc.v1})
		})
	}
}

// podcastSettings is the podcast part of Config in a form that compares with ==.
type podcastSettings struct {
	Enabled                                                     bool
	TTSProfile, TTSBaseURL, TTSLanguage, WhisperURL, WhisperMod string
	Dir                                                         string
	Voices, Hosts                                               [2]string
	Show                                                        string
	Lookback                                                    time.Duration
	Effort                                                      string
}

func podcastPart(c *Config) podcastSettings {
	return podcastSettings{
		c.PodcastEnabled, c.TTSProfile, c.TTSBaseURL, c.TTSLanguage, c.WhisperBaseURL, c.WhisperModel,
		c.PodcastDir, c.PodcastVoices, c.PodcastHosts, c.PodcastShowName, c.PodcastLookback,
		c.PodcastReasoningEffort,
	}
}

func TestPodcastParsing(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		check func(t *testing.T, c *Config)
	}{
		{
			name: "all overridden",
			env: map[string]string{
				"PODCAST_ENABLED": "true", "TTS_PROFILE": "de", "TTS_BASE_URL": "https://tts.example/v1", "TTS_LANGUAGE": "English",
				"WHISPER_BASE_URL": "https://whisper.example/v1", "WHISPER_MODEL": "m",
				"PODCAST_DIR": "/tmp/p", "PODCAST_VOICES": " sohee , ryan ", "PODCAST_HOSTS": "Анна, Борис",
				"PODCAST_SHOW_NAME": "Шоу", "PODCAST_LOOKBACK": "36h", "PODCAST_REASONING_EFFORT": "low",
			},
			check: func(t *testing.T, c *Config) {
				want := podcastSettings{true, "de", "https://tts.example/v1", "English", "https://whisper.example/v1", "m",
					"/tmp/p", [2]string{"sohee", "ryan"}, [2]string{"Анна", "Борис"}, "Шоу", 36 * time.Hour, "low"}
				if got := podcastPart(c); got != want {
					t.Errorf("got %+v\nwant %+v", got, want)
				}
			},
		},
		{
			name:  "enabled accepts 1",
			env:   map[string]string{"PODCAST_ENABLED": "1"},
			check: func(t *testing.T, c *Config) { expect(t, c.PodcastEnabled, true) },
		},
		{
			name:  "enabled false",
			env:   map[string]string{"PODCAST_ENABLED": "false"},
			check: func(t *testing.T, c *Config) { expect(t, c.PodcastEnabled, false) },
		},
		{
			name:  "empty WHISPER_BASE_URL disables QA",
			env:   map[string]string{"WHISPER_BASE_URL": ""},
			check: func(t *testing.T, c *Config) { expect(t, c.WhisperBaseURL, "") },
		},
		{
			name:  "empty PODCAST_REASONING_EFFORT omits the field",
			env:   map[string]string{"PODCAST_REASONING_EFFORT": ""},
			check: func(t *testing.T, c *Config) { expect(t, c.PodcastReasoningEffort, "") },
		},
		{
			name:  "TTS language follows SUMMARY_LANGUAGE",
			env:   map[string]string{"SUMMARY_LANGUAGE": "English"},
			check: func(t *testing.T, c *Config) { expect(t, c.TTSLanguage, "English") },
		},
		{
			name:  "Russian alias in SUMMARY_LANGUAGE is mapped",
			env:   map[string]string{"SUMMARY_LANGUAGE": "ru"},
			check: func(t *testing.T, c *Config) { expect(t, c.TTSLanguage, "Russian") },
		},
		{
			name:  "TTS_LANGUAGE ru is mapped and trimmed",
			env:   map[string]string{"TTS_LANGUAGE": " ru "},
			check: func(t *testing.T, c *Config) { expect(t, c.TTSLanguage, "Russian") },
		},
		{
			name:  "TTS_LANGUAGE Русский is mapped",
			env:   map[string]string{"TTS_LANGUAGE": "Русский"},
			check: func(t *testing.T, c *Config) { expect(t, c.TTSLanguage, "Russian") },
		},
		{
			name:  "TTS_LANGUAGE wins over SUMMARY_LANGUAGE",
			env:   map[string]string{"SUMMARY_LANGUAGE": "Russian", "TTS_LANGUAGE": "Auto"},
			check: func(t *testing.T, c *Config) { expect(t, c.TTSLanguage, "Auto") },
		},
		{
			name:  "blank show name falls back to the default",
			env:   map[string]string{"PODCAST_SHOW_NAME": "   "},
			check: func(t *testing.T, c *Config) { expect(t, c.PodcastShowName, "Дайджест Хакер Ньюс") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, with(serviceSecrets, tc.env))
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			tc.check(t, cfg)
		})
	}
}

func TestPodcastParsingErrors(t *testing.T) {
	cases := []struct {
		env     map[string]string
		wantErr string
	}{
		{map[string]string{"PODCAST_VOICES": "vivian"}, "PODCAST_VOICES"},
		{map[string]string{"PODCAST_VOICES": "vivian,aiden,ryan"}, "PODCAST_VOICES"},
		{map[string]string{"PODCAST_VOICES": "vivian, "}, "PODCAST_VOICES"},
		{map[string]string{"PODCAST_HOSTS": "Марина"}, "PODCAST_HOSTS"},
		{map[string]string{"PODCAST_HOSTS": ",Олег"}, "PODCAST_HOSTS"},
		{map[string]string{"PODCAST_LOOKBACK": "twelve hours"}, "PODCAST_LOOKBACK"},
		{map[string]string{"PODCAST_LOOKBACK": "0s"}, "PODCAST_LOOKBACK"},
		{map[string]string{"PODCAST_LOOKBACK": "-1h"}, "PODCAST_LOOKBACK"},
		{map[string]string{"PODCAST_ENABLED": "yes please"}, "PODCAST_ENABLED"},
		{map[string]string{"TTS_PROFILE": "fr"}, "TTS_PROFILE"},
		{map[string]string{"TTS_PROFILE": "russian"}, "TTS_PROFILE"},
		// A reference must be embedded in the binary: caught at startup, not
		// as an error on every chunk of the first episode.
		{map[string]string{"PODCAST_VOICES": "albus865,ref:ruls-4372"}, "ruls-2826"},
		{map[string]string{"PODCAST_VOICES": "albus865,ref:"}, "PODCAST_VOICES"},
		// The German CustomVoice model has only its built-in speakers.
		{map[string]string{"TTS_PROFILE": "de", "PODCAST_VOICES": "vivian,ref:ruls-2826"}, "PODCAST_VOICES"},
	}
	for _, tc := range cases {
		t.Run(tc.wantErr+"="+firstValue(tc.env), func(t *testing.T) {
			setEnv(t, with(serviceSecrets, tc.env))
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Load error = %v, want one mentioning %s", err, tc.wantErr)
			}
			// Tools parse the same settings, so they reject the same mistakes.
			_, err = LoadForTools()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("LoadForTools error = %v, want one mentioning %s", err, tc.wantErr)
			}
			_, err = LoadForRender()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("LoadForRender error = %v, want one mentioning %s", err, tc.wantErr)
			}
		})
	}
}

// Load keeps its exact requirements; LoadForTools needs only the model key,
// LoadForRender none.
func TestLoadRequirements(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		loadErr   string // "" = success
		toolsErr  string
		renderErr string
	}{
		{"all secrets", serviceSecrets, "", "", ""},
		{"nothing set", nil, "TAVILY_API_KEY is required", "ANTHROPIC_API_KEY or NEBIUS_API_KEY is required", ""},
		{"only nebius", map[string]string{"NEBIUS_API_KEY": "neb"}, "TAVILY_API_KEY is required", "", ""},
		{"only anthropic", map[string]string{"ANTHROPIC_API_KEY": "sk-ant"}, "TAVILY_API_KEY is required", "", ""},
		{"no telegram token", with(serviceSecrets, map[string]string{"TELEGRAM_TOKEN": ""}), "TELEGRAM_TOKEN is required", "", ""},
		{"no chat id", with(serviceSecrets, map[string]string{"TELEGRAM_CHAT_ID": ""}), "TELEGRAM_CHAT_ID is required", "", ""},
		{"no model key", with(serviceSecrets, map[string]string{"NEBIUS_API_KEY": ""}),
			"ANTHROPIC_API_KEY or NEBIUS_API_KEY is required", "ANTHROPIC_API_KEY or NEBIUS_API_KEY is required", ""},
		// With Claude, Token Factory's key is no longer needed.
		{"anthropic instead of nebius", with(serviceSecrets, map[string]string{"NEBIUS_API_KEY": "", "ANTHROPIC_API_KEY": "sk-ant"}), "", "", ""},
		{"blank anthropic key is no key", with(serviceSecrets, map[string]string{"NEBIUS_API_KEY": "", "ANTHROPIC_API_KEY": "  "}),
			"ANTHROPIC_API_KEY or NEBIUS_API_KEY is required", "ANTHROPIC_API_KEY or NEBIUS_API_KEY is required", ""},
		{"parse errors come before missing secrets", map[string]string{"TOP_N": "x"}, "invalid TOP_N", "invalid TOP_N", "invalid TOP_N"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			for _, run := range []struct {
				name    string
				load    func() (*Config, error)
				wantErr string
			}{{"Load", Load, tc.loadErr}, {"LoadForTools", LoadForTools, tc.toolsErr}, {"LoadForRender", LoadForRender, tc.renderErr}} {
				cfg, err := run.load()
				switch {
				case run.wantErr == "" && err != nil:
					t.Errorf("%s: unexpected error %v", run.name, err)
				case run.wantErr != "" && (err == nil || !strings.Contains(err.Error(), run.wantErr)):
					t.Errorf("%s: error = %v, want %q", run.name, err, run.wantErr)
				case run.wantErr == "" && cfg == nil:
					t.Errorf("%s: nil config", run.name)
				}
			}
		})
	}
}

// The refactor must not move any pre-existing default.
func TestLoadExistingDefaults(t *testing.T) {
	setEnv(t, serviceSecrets)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	expect(t, c.SummaryLanguage, "Russian")
	expect(t, c.NebiusModel, "deepseek-ai/DeepSeek-V4-Flash-0731")
	expect(t, c.JudgeModel, "MiniMaxAI/MiniMax-M3")
	expect(t, c.FallbackModel, "zai-org/GLM-5.3")
	expect(t, c.NebiusBaseURL, "https://api.studio.nebius.com/v1")
	expect(t, c.FetchInterval, time.Hour)
	expect(t, c.TopN, 10)
	expect(t, c.MaxToolCalls, 12)
	expect(t, c.ReasoningEffort, "low")
	expect(t, c.ModelMaxTokens, 16000)
	expect(t, c.DigestEnabled, true)
	expect(t, strings.Join(c.DigestTimes, ","), "06:00,20:00")
	expect(t, c.DigestLocation.String(), "Europe/Berlin")
	expect(t, c.SiteBaseURL, "https://digest.siriusfrk.ru")
	expect(t, c.WebListenAddr, ":8080")
	expect(t, c.TelegraphAuthor, "HN Digest")
}

// claudeSettings is the Claude part of Config in a form that compares with ==.
type claudeSettings struct {
	UsesClaude                     bool
	Model, Judge, Fallback, Effort string
}

func claudePart(c *Config) claudeSettings {
	return claudeSettings{c.UsesClaude(), c.ClaudeModel, c.ClaudeJudgeModel, c.ClaudeFallbackModel, c.ClaudeEffort}
}

func TestClaudeParsing(t *testing.T) {
	claude := with(serviceSecrets, map[string]string{"NEBIUS_API_KEY": "", "ANTHROPIC_API_KEY": " sk-ant "})
	cases := []struct {
		name string
		env  map[string]string
		want claudeSettings
	}{
		// Without the key the service stays on Token Factory; the Claude
		// settings are still read and checked.
		{"no key: Token Factory", serviceSecrets, claudeSettings{false, "claude-haiku-5-5", "claude-sonnet-5-5", "claude-sonnet-5-5", "low"}},
		{"defaults: Haiku writes, Sonnet judges and backs up, low effort", claude,
			claudeSettings{true, "claude-haiku-5-5", "claude-sonnet-5-5", "claude-sonnet-5-5", "low"}},
		{"overridden and trimmed", with(claude, map[string]string{"CLAUDE_MODEL": " claude-sonnet-5-5 ",
			"CLAUDE_JUDGE_MODEL": "claude-opus-5-5", "CLAUDE_FALLBACK_MODEL": "claude-opus-5-5", "CLAUDE_EFFORT": " High "}),
			claudeSettings{true, "claude-sonnet-5-5", "claude-opus-5-5", "claude-opus-5-5", "high"}},
		{"blank values take the defaults", with(claude, map[string]string{"CLAUDE_MODEL": " ", "CLAUDE_JUDGE_MODEL": "", "CLAUDE_EFFORT": " "}),
			claudeSettings{true, "claude-haiku-5-5", "claude-sonnet-5-5", "claude-sonnet-5-5", "low"}},
		{"empty CLAUDE_FALLBACK_MODEL turns the fallback off", with(claude, map[string]string{"CLAUDE_FALLBACK_MODEL": ""}),
			claudeSettings{true, "claude-haiku-5-5", "claude-sonnet-5-5", "", "low"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			for _, run := range []struct {
				name string
				load func() (*Config, error)
			}{{"Load", Load}, {"LoadForTools", LoadForTools}} {
				cfg, err := run.load()
				if err != nil {
					t.Fatalf("%s: %v", run.name, err)
				}
				if got := claudePart(cfg); got != tc.want {
					t.Errorf("%s: got %+v, want %+v", run.name, got, tc.want)
				}
			}
		})
	}
}

// ModelNames reports the provider in use: Token Factory's models stay what
// they were without the key.
func TestModelNames(t *testing.T) {
	setEnv(t, serviceSecrets)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	m, j, f := c.ModelNames()
	expect(t, m+"|"+j+"|"+f, "deepseek-ai/DeepSeek-V4-Flash-0731|MiniMaxAI/MiniMax-M3|zai-org/GLM-5.3")

	setEnv(t, with(serviceSecrets, map[string]string{"ANTHROPIC_API_KEY": "sk-ant"}))
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	m, j, f = c.ModelNames()
	expect(t, m+"|"+j+"|"+f, "claude-haiku-5-5|claude-sonnet-5-5|claude-sonnet-5-5")
}

func TestClaudeEffortErrors(t *testing.T) {
	// "none" is Token Factory's; Claude's thinking cannot be switched off.
	for _, effort := range []string{"none", "minimal", "lowest"} {
		t.Run(effort, func(t *testing.T) {
			setEnv(t, with(serviceSecrets, map[string]string{"ANTHROPIC_API_KEY": "sk-ant", "CLAUDE_EFFORT": effort}))
			for name, load := range map[string]func() (*Config, error){"Load": Load, "LoadForTools": LoadForTools, "LoadForRender": LoadForRender} {
				if _, err := load(); err == nil || !strings.Contains(err.Error(), "CLAUDE_EFFORT") {
					t.Errorf("%s error = %v, want one mentioning CLAUDE_EFFORT", name, err)
				}
			}
		})
	}
}

// researchSettings is the research part of Config in a form that compares with ==.
type researchSettings struct {
	Enabled                          bool
	DailyLimit, UserLimit, SiteLimit int
}

func researchPart(c *Config) researchSettings {
	return researchSettings{c.ResearchEnabled, c.ResearchDailyLimit, c.ResearchUserDailyLimit, c.ResearchSiteDailyLimit}
}

func TestResearchParsing(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want researchSettings
	}{
		{"defaults: off, 10 a day, 3 per user, 4 from the site", nil, researchSettings{false, 10, 3, 4}},
		{"enabled", map[string]string{"RESEARCH_ENABLED": "true"}, researchSettings{true, 10, 3, 4}},
		{"enabled accepts 1", map[string]string{"RESEARCH_ENABLED": "1"}, researchSettings{true, 10, 3, 4}},
		{"explicitly off", map[string]string{"RESEARCH_ENABLED": "false"}, researchSettings{false, 10, 3, 4}},
		{"blank values take the defaults", map[string]string{"RESEARCH_ENABLED": " ", "RESEARCH_DAILY_LIMIT": "",
			"RESEARCH_USER_DAILY_LIMIT": "  ", "RESEARCH_SITE_DAILY_LIMIT": " "}, researchSettings{false, 10, 3, 4}},
		{"limits overridden and trimmed", map[string]string{"RESEARCH_ENABLED": " true ", "RESEARCH_DAILY_LIMIT": " 25 ",
			"RESEARCH_USER_DAILY_LIMIT": "1", "RESEARCH_SITE_DAILY_LIMIT": " 2 "}, researchSettings{true, 25, 1, 2}},
		{"a user limit above the daily one is allowed", map[string]string{"RESEARCH_DAILY_LIMIT": "2",
			"RESEARCH_USER_DAILY_LIMIT": "5"}, researchSettings{false, 2, 5, 4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, with(serviceSecrets, tc.env))
			for _, run := range []struct {
				name string
				load func() (*Config, error)
			}{{"Load", Load}, {"LoadForTools", LoadForTools}} {
				cfg, err := run.load()
				if err != nil {
					t.Fatalf("%s: %v", run.name, err)
				}
				if got := researchPart(cfg); got != tc.want {
					t.Errorf("%s: got %+v, want %+v", run.name, got, tc.want)
				}
			}
		})
	}
}

func TestResearchParsingErrors(t *testing.T) {
	cases := []struct {
		env     map[string]string
		wantErr string
	}{
		{map[string]string{"RESEARCH_ENABLED": "yes please"}, "RESEARCH_ENABLED"},
		{map[string]string{"RESEARCH_DAILY_LIMIT": "0"}, "RESEARCH_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_DAILY_LIMIT": "-1"}, "RESEARCH_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_DAILY_LIMIT": "ten"}, "RESEARCH_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_DAILY_LIMIT": "2.5"}, "RESEARCH_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_USER_DAILY_LIMIT": "0"}, "RESEARCH_USER_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_USER_DAILY_LIMIT": "three"}, "RESEARCH_USER_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_SITE_DAILY_LIMIT": "0"}, "RESEARCH_SITE_DAILY_LIMIT"},
		{map[string]string{"RESEARCH_SITE_DAILY_LIMIT": "few"}, "RESEARCH_SITE_DAILY_LIMIT"},
	}
	for _, tc := range cases {
		t.Run(tc.wantErr+"="+firstValue(tc.env), func(t *testing.T) {
			setEnv(t, with(serviceSecrets, tc.env))
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Load error = %v, want one mentioning %s", err, tc.wantErr)
			}
			_, err = LoadForTools()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("LoadForTools error = %v, want one mentioning %s", err, tc.wantErr)
			}
		})
	}
}

func expect[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func firstValue(m map[string]string) string {
	for _, v := range m {
		return v
	}
	return ""
}

func TestReportAt(t *testing.T) {
	setEnv(t, with(serviceSecrets, map[string]string{"DATABASE_URL": "postgres://x"}))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ReportTimes) != 0 {
		t.Errorf("ReportTimes = %v, want none by default (a post per story)", cfg.ReportTimes)
	}

	setEnv(t, with(serviceSecrets, map[string]string{"DATABASE_URL": "postgres://x", "REPORT_AT": "09:00, 13:00,,17:00,21:00"}))
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.ReportTimes, " ") != "09:00 13:00 17:00 21:00" {
		t.Errorf("ReportTimes = %v", cfg.ReportTimes)
	}

	setEnv(t, with(serviceSecrets, map[string]string{"DATABASE_URL": "postgres://x", "REPORT_AT": "9am"}))
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "REPORT_AT") {
		t.Errorf("err = %v, want a REPORT_AT error", err)
	}
}

func TestSources(t *testing.T) {
	base := with(serviceSecrets, map[string]string{"DATABASE_URL": "postgres://x"})
	setEnv(t, base)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Sources, ",") != "hackernews" || cfg.HNMinPoints != 0 || cfg.LobstersMinScore != 25 {
		t.Errorf("defaults: %v %d %d", cfg.Sources, cfg.HNMinPoints, cfg.LobstersMinScore)
	}
	setEnv(t, with(base, map[string]string{"SOURCES": "hackernews, lobsters,feeds,lobsters", "HN_MIN_POINTS": "100"}))
	if cfg, err = Load(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Sources, ",") != "hackernews,lobsters,feeds" || cfg.HNMinPoints != 100 {
		t.Errorf("parsed: %v %d", cfg.Sources, cfg.HNMinPoints)
	}
	for _, bad := range []map[string]string{{"SOURCES": "reddit"}, {"HN_MIN_POINTS": "-1"}} {
		setEnv(t, with(base, bad))
		if _, err := Load(); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
