package pipeline

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/model/openaicompat"
)

// TestLiveWriterFallback writes the real 2026-09-29-2 episode through the
// production wiring with the writer's primary model missing, so every writer
// call takes the fallback the way it does when DeepSeek is dropped from the
// catalogue or fails a call. Opt-in: it costs real tokens and takes minutes.
//
//	PODCAST_LIVE=1 LLM_API_KEY=… [PODCAST_LIVE_OUT=script.txt] \
//	  go test -run TestLiveWriterFallback -timeout 25m -v ./internal/podcast/pipeline/
//
// With the fallback on "none" this run produced 92 turns and 145,691 runes
// (~193 min), 47% of the letters Latin: GLM-5.3's reasoning read out as
// dialogue. On "low": 96 turns, 13,550 runes, 0.26% Latin, in 63 s.
func TestLiveWriterFallback(t *testing.T) {
	if os.Getenv("PODCAST_LIVE") != "1" {
		t.Skip("set PODCAST_LIVE=1 to call the real models")
	}
	cfg, err := config.LoadForTools()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OpenAIFallbackModel == "" {
		t.Skip("FALLBACK_MODEL is empty: there is no fallback to test")
	}
	// This measures an OpenAI-compatible provider's fallback: an ANTHROPIC_API_KEY in the
	// shell would switch the writer to Claude.
	cfg.AnthropicAPIKey = ""
	if cfg.OpenAIAPIKey == "" {
		t.Skip("LLM_API_KEY is empty: this test runs on an OpenAI-compatible provider")
	}
	cfg.OpenAIModel = "zai-org/no-such-model" // answers 404
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// The judge as cmd/summarizator builds it; only the writer is forced onto
	// its fallback.
	judgeOpts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	judge := openaicompat.NewFallback(openaicompat.New(cfg.OpenAIAPIKey, cfg.OpenAIJudgeModel, cfg.OpenAIBaseURL, judgeOpts...),
		openaicompat.New(cfg.OpenAIAPIKey, cfg.OpenAIFallbackModel, cfg.OpenAIBaseURL, judgeOpts...), logger)
	pl, err := Build(cfg, judge, logger)
	if err != nil {
		t.Fatal(err)
	}

	article, err := os.ReadFile("../testdata/digest_2026-09-29-2.md")
	if err != nil {
		t.Fatal(err)
	}
	d := domain.Digest{
		Slug:        "2026-09-29-2",
		Title:       "DevDay, который съел подписку: OpenAI меняет правила, а агенты — чужие границы",
		Article:     string(article),
		PeriodStart: time.Date(2026, 9, 29, 4, 17, 28, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 9, 29, 18, 0, 0, 0, time.UTC),
		PublishedAt: time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 23*time.Minute)
	defer cancel()
	script, st, err := pl.Writer.WriteWithStats(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("PODCAST_LIVE_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(script.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	text := script.String()
	share := latinShare(text)
	t.Logf("fallback %s (effort %q): %d turns, %d runes, latin %.2f%%, stats %+v",
		cfg.OpenAIFallbackModel, cfg.ReasoningEffort, script.NumTurns(), script.Runes(), 100*share, st)

	if len(script.Segments) != 5 {
		t.Errorf("segments = %d, want opening + 3 sections + closing", len(script.Segments))
	}
	// The same bounds as internal/podcast.TestLiveWrite; the DeepSeek episode
	// of this digest is 11,497 runes.
	if r := script.Runes(); r < 5000 || r > 18000 {
		t.Errorf("runes = %d, outside any plausible episode", r)
	}
	if strings.Contains(text, "think>") {
		t.Error("script contains a reasoning tag")
	}
	// The DeepSeek episode is 0.3% Latin (brand names are transcribed).
	if share > 0.02 {
		t.Errorf("%.1f%% of the letters are Latin: reasoning leaked into the dialogue", 100*share)
	}
}

// latinShare is the fraction of letters in s that are Latin.
func latinShare(s string) float64 {
	var latin, letters int
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		letters++
		if unicode.Is(unicode.Latin, r) {
			latin++
		}
	}
	if letters == 0 {
		return 0
	}
	return float64(latin) / float64(letters)
}
