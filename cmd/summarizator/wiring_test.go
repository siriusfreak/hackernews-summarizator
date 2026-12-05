package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
)

// configKeys is every variable config reads, so a test's configuration does
// not depend on what the developer's shell exports.
var configKeys = []string{
	"TAVILY_API_KEY", "GITHUB_TOKEN", "LLM_PROVIDER", "LLM_API_KEY", "LLM_BASE_URL", "LLM_MODEL",
	"LLM_JUDGE_MODEL", "LLM_FALLBACK_MODEL", "LLM_EFFORT", "LLM_JUDGE_EFFORT", "LLM_FALLBACK_EFFORT", "LLM_MAX_TOKENS_FIELD", "TELEGRAM_TOKEN", "TELEGRAM_CHAT_ID", "DATABASE_URL", "SUMMARY_LANGUAGE",
	"FETCH_INTERVAL", "TOP_N", "MAX_TOOL_CALLS", "TELEGRAPH_TOKEN", "TELEGRAPH_AUTHOR",
	"SITE_BASE_URL", "TELEGRAM_IV_RHASH", "WEB_LISTEN_ADDR", "DIGEST_ENABLED",
	"MODEL_MAX_TOKENS", "DIGEST_AT", "DIGEST_TZ",
	"PODCAST_ENABLED", "TTS_PROFILE", "TTS_BASE_URL", "TTS_LANGUAGE", "WHISPER_BASE_URL", "WHISPER_MODEL",
	"PODCAST_DIR", "PODCAST_VOICES", "PODCAST_HOSTS", "PODCAST_SHOW_NAME", "PODCAST_LOOKBACK",
	"PODCAST_REASONING_EFFORT",
	"RESEARCH_ENABLED", "RESEARCH_DAILY_LIMIT", "RESEARCH_USER_DAILY_LIMIT",
	"ANTHROPIC_API_KEY", "CLAUDE_MODEL", "CLAUDE_JUDGE_MODEL", "CLAUDE_FALLBACK_MODEL", "CLAUDE_EFFORT",
}

// loadConfig loads the service configuration from exactly env (plus
// nothing the shell exports), through the production config.Load.
func loadConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	for _, k := range configKeys {
		t.Setenv(k, "") // registers the restore
		os.Unsetenv(k)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

// TestBuildResearchWiring checks how main wires the deep dives for each
// switch: the button under feed posts, the worker, the generator it shares
// with the daily digest, and the service the bot and the site hold.
func TestBuildResearchWiring(t *testing.T) {
	cases := []struct {
		name                     string
		research, digest, podcst string
		chat                     string
		wantButton, wantWorker   bool
		wantDigest, wantBot      bool
	}{
		{name: "research on", research: "true", digest: "true", podcst: "true", chat: "-100123",
			wantButton: true, wantWorker: true, wantDigest: true, wantBot: true},
		// The deep dives need the generator even with the daily digest off.
		{name: "research on, daily digest off", research: "true", digest: "false", podcst: "false", chat: "-100123",
			wantButton: true, wantWorker: true, wantDigest: true, wantBot: true},
		{name: "research off", research: "false", digest: "true", podcst: "true", chat: "-100123",
			wantDigest: true, wantBot: true},
		{name: "research and digest off", research: "false", digest: "false", podcst: "false", chat: "-100123",
			wantBot: true},
		// Nothing would answer a press: no button, though the site can
		// still order deep dives.
		{name: "research on, no bot listener", research: "true", digest: "true", podcst: "false", chat: "@channel",
			wantWorker: true, wantDigest: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tg := newFakeBotAPI("WIRING-TOKEN")
			srv := httptest.NewServer(tg)
			defer srv.Close()
			cfg := loadConfig(t, map[string]string{
				"TAVILY_API_KEY": "tvly-test", "LLM_PROVIDER": "openai", "LLM_API_KEY": "sk-test", "LLM_MODEL": "gpt-test",
				"TTS_BASE_URL":   "http://tts.invalid/v1",
				"TELEGRAM_TOKEN": "WIRING-TOKEN", "TELEGRAM_CHAT_ID": tc.chat,
				"SITE_BASE_URL":    "https://digest.example",
				"RESEARCH_ENABLED": tc.research, "DIGEST_ENABLED": tc.digest, "PODCAST_ENABLED": tc.podcst,
				"PODCAST_DIR": t.TempDir(),
			})
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			a, err := build(cfg, nil, logger, telegram.WithAPIBase(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			if a.publisher.APIBase() != srv.URL {
				t.Fatalf("publisher talks to %s, want the fake %s", a.publisher.APIBase(), srv.URL)
			}
			if got := a.researchWorker != nil; got != tc.wantWorker {
				t.Errorf("research worker built = %v, want %v", got, tc.wantWorker)
			}
			if got := a.digest != nil; got != tc.wantDigest {
				t.Errorf("digest generator built = %v, want %v", got, tc.wantDigest)
			}
			if got := a.bot != nil; got != tc.wantBot {
				t.Errorf("bot listener built = %v, want %v", got, tc.wantBot)
			}
			if got := a.podcast != nil; got != (tc.podcst == "true") {
				t.Errorf("podcast worker built = %v, want %v", got, tc.podcst == "true")
			}
			// The service is always there, for the bot and the site; off,
			// it refuses every request without touching the store.
			if a.research == nil || a.research.Enabled() != (tc.research == "true") {
				t.Fatalf("research service %v, enabled %v", a.research, a.research.Enabled())
			}
			if tc.research != "true" {
				_, outcome, err := a.research.Request(context.Background(), "hackernews", "1", domain.ResearchViaSite, 0)
				if err != nil || outcome != domain.ResearchDisabled {
					t.Errorf("request with research off: %v, %v", outcome, err)
				}
			}

			// The button rides on the feed post.
			if _, err := a.publisher.Publish(context.Background(), domain.Summary{
				SourceName: "hackernews", StoryID: "49884363", Title: "Flock", Text: "Текст.",
			}); err != nil {
				t.Fatal(err)
			}
			posts := tg.callsOf("sendMessage")
			if len(posts) != 1 {
				t.Fatalf("sendMessage calls: %d", len(posts))
			}
			markup, hasButton := posts[0].Body["reply_markup"]
			if hasButton != tc.wantButton {
				t.Fatalf("feed post reply_markup = %v, want a button: %v", markup, tc.wantButton)
			}
			if hasButton {
				if got := str(posts[0].Body, "reply_markup"); got != "" {
					t.Fatalf("reply_markup is a string %q", got)
				}
				rows, _ := dig(posts[0].Body, "reply_markup", "inline_keyboard").([]any)
				if len(rows) != 1 {
					t.Fatalf("keyboard %v", markup)
				}
				row, _ := rows[0].([]any)
				btn, _ := row[0].(map[string]any)
				if len(row) != 1 || str(btn, "text") != telegram.ResearchButtonText || str(btn, "callback_data") != "rs:hackernews:49884363" {
					t.Errorf("button %v", btn)
				}
			}
		})
	}
}

// With ANTHROPIC_API_KEY alone the service loads and wires on Claude.
func TestBuildOnClaude(t *testing.T) {
	tg := newFakeBotAPI("WIRING-TOKEN")
	srv := httptest.NewServer(tg)
	defer srv.Close()
	cfg := loadConfig(t, map[string]string{
		"TAVILY_API_KEY": "tvly-test", "ANTHROPIC_API_KEY": "sk-ant-test", "TTS_BASE_URL": "http://tts.invalid/v1",
		"TELEGRAM_TOKEN": "WIRING-TOKEN", "TELEGRAM_CHAT_ID": "-100123",
		"RESEARCH_ENABLED": "true", "DIGEST_ENABLED": "true", "PODCAST_ENABLED": "true",
		"PODCAST_DIR": t.TempDir(),
	})
	if !cfg.UsesClaude() {
		t.Fatal("ANTHROPIC_API_KEY did not switch the models to Claude")
	}
	a, err := build(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), telegram.WithAPIBase(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if a.digest == nil || a.podcast == nil || a.researchWorker == nil || a.bot == nil {
		t.Errorf("app %+v", a)
	}
}

// TestListenerCanRun mirrors bot.New's check of the chat id.
func TestListenerCanRun(t *testing.T) {
	for chat, want := range map[string]bool{"-1001234567890": true, "12345": true, "@channel": false, "": false} {
		if got := listenerCanRun(chat); got != want {
			t.Errorf("listenerCanRun(%q) = %v, want %v", chat, got, want)
		}
	}
}
