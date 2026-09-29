package podcast

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/model/openaicompat"
)

// TestLiveWrite runs the whole script pipeline on the real 2026-09-29-2 article
// with the production models. Opt-in: it costs real tokens and takes minutes.
//
//	PODCAST_LIVE=1 NEBIUS_API_KEY=… [PODCAST_LIVE_OUT=script.txt] \
//	  go test -run TestLiveWrite -timeout 20m -v ./internal/podcast/
func TestLiveWrite(t *testing.T) {
	if os.Getenv("PODCAST_LIVE") != "1" {
		t.Skip("set PODCAST_LIVE=1 to call the real models")
	}
	key := os.Getenv("NEBIUS_API_KEY")
	if key == "" {
		t.Fatal("NEBIUS_API_KEY is not set")
	}
	base := scriptLiveEnv("NEBIUS_BASE_URL", "https://api.tokenfactory.nebius.com/v1")
	fallback := scriptLiveEnv("FALLBACK_MODEL", "zai-org/GLM-5.3")
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Built the way cmd/summarizator builds its models; the writer gets its
	// own instance with reasoning effort "none".
	build := func(id, effort string) adkmodel.LLM {
		opts := []openaicompat.Option{
			openaicompat.WithReasoningEffort(effort),
			openaicompat.WithMaxTokens(openaicompat.DefaultMaxTokens),
		}
		return openaicompat.NewFallback(openaicompat.New(key, id, base, opts...),
			openaicompat.New(key, fallback, base, opts...), logger)
	}
	writer := build(scriptLiveEnv("NEBIUS_MODEL", "deepseek-ai/DeepSeek-V4-Flash-0731"), "none")
	judge := build(scriptLiveEnv("JUDGE_MODEL", "MiniMaxAI/MiniMax-M3"), "low")

	show := Show{Name: "Дайджест Хакер Ньюс", Hosts: [2]Host{{"Марина", "vivian"}, {"Олег", "aiden"}}}
	w := NewWriter(writer, judge, show, "Russian", logger)
	d := domain.Digest{
		Slug:        "2026-09-29-2",
		Title:       "DevDay, который съел подписку: OpenAI меняет правила, а агенты — чужие границы",
		Article:     scriptRealArticle(t),
		PeriodStart: time.Date(2026, 9, 29, 4, 17, 28, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 9, 29, 18, 0, 0, 0, time.UTC),
		PublishedAt: time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()
	script, st, err := w.WriteWithStats(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("PODCAST_LIVE_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(script.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("episode: %s", w.EpisodeLabel(d))
	t.Logf("stats: %+v", st)
	t.Logf("estimated length: %.1f min", float64(script.Runes())/scriptRunesPerMinute)

	if len(script.Segments) != 5 {
		t.Errorf("segments = %d, want opening + 3 sections + closing", len(script.Segments))
	}
	if r := script.Runes(); r < 5000 || r > 18000 {
		t.Errorf("runes = %d, outside any plausible episode", r)
	}
	if !strings.Contains(script.Segments[0].Turns[0].Text, "Дайджест Хакер Ньюс") {
		t.Errorf("greeting does not name the show: %q", script.Segments[0].Turns[0].Text)
	}
	for i, seg := range script.Segments {
		for _, turn := range seg.Turns {
			if chunks := Chunks(ForSpeech(turn.Text), ChunkMaxRunes); len(chunks) == 0 {
				t.Errorf("segment %d: turn renders to nothing: %q", i, turn.Text)
			}
		}
	}
}

func scriptLiveEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
