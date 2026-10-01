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
	"hackernews-summarizator/internal/tts"
)

// TestLiveWrite runs the whole script pipeline on the real 2026-09-29-2 article
// with the production models. Opt-in: it costs real tokens and takes minutes.
//
//	PODCAST_LIVE=1 NEBIUS_API_KEY=… [PODCAST_LIVE_OUT=script.txt] \
//	  go test -run TestLiveWrite -timeout 20m -v ./internal/podcast/
func TestLiveWrite(t *testing.T) {
	writer, judge, logger := scriptLiveModels(t)
	w := NewWriter(writer, judge, liveShow, "Russian", logger)
	d := liveDigest(t)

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

// TestLiveGlossary runs only the glossary call on the real article: one
// writer call, seconds instead of minutes.
//
//	PODCAST_LIVE=1 NEBIUS_API_KEY=… go test -run TestLiveGlossary -v ./internal/podcast/
func TestLiveGlossary(t *testing.T) {
	writer, _, logger := scriptLiveModels(t)
	w := NewWriter(writer, nil, liveShow, "Russian", logger)
	d := liveDigest(t)
	article, _ := articleBrands.Replace(d.Article)
	title, _ := articleBrands.Replace(d.Title)
	var st WriteStats
	ep := w.glossary(context.Background(), d.Slug, title, article, &st)
	t.Logf("items %d, kept %d", st.GlossaryItems, st.GlossaryKept)
	if st.GlossaryKept < st.GlossaryItems/2 {
		t.Errorf("kept %d of %d", st.GlossaryKept, st.GlossaryItems)
	}
	out, _ := ep.article.Replace(article)
	for _, name := range []string{"Muse", "Googlebook", "DAWO", "Golden Gate", "DraftKings"} {
		if strings.Contains(out, name) {
			t.Errorf("%s is still Latin in the article", name)
		}
	}
	if left := latinNameWords(out); len(left) > 0 {
		t.Logf("Latin left for the writer: %v", left)
	}
}

// liveShow is for the writer, which only needs the names.
var liveShow = Show{Name: "Дайджест Хакер Ньюс", Hosts: [2]Host{{"Марина", tts.ServerVoice("albus865")}, {"Олег", tts.ServerVoice("aiden")}}}

func liveDigest(t *testing.T) domain.Digest {
	return domain.Digest{
		Slug:        "2026-09-29-2",
		Title:       "DevDay, который съел подписку: OpenAI меняет правила, а агенты — чужие границы",
		Article:     scriptRealArticle(t),
		PeriodStart: time.Date(2026, 9, 29, 4, 17, 28, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 9, 29, 18, 0, 0, 0, time.UTC),
		PublishedAt: time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
	}
}

// scriptLiveModels builds the writer and the judge the way cmd/summarizator
// does; the writer's primary gets its own instance with reasoning effort
// "none".
func scriptLiveModels(t *testing.T) (writer, judge adkmodel.LLM, logger *slog.Logger) {
	t.Helper()
	if os.Getenv("PODCAST_LIVE") != "1" {
		t.Skip("set PODCAST_LIVE=1 to call the real models")
	}
	key := os.Getenv("NEBIUS_API_KEY")
	if key == "" {
		t.Fatal("NEBIUS_API_KEY is not set")
	}
	base := scriptLiveEnv("NEBIUS_BASE_URL", "https://api.tokenfactory.nebius.com/v1")
	fallback := scriptLiveEnv("FALLBACK_MODEL", "zai-org/GLM-5.3")
	logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	opts := func(effort string) []openaicompat.Option {
		return []openaicompat.Option{
			openaicompat.WithReasoningEffort(effort),
			openaicompat.WithMaxTokens(openaicompat.DefaultMaxTokens),
		}
	}
	// The fallback always keeps the global effort "low", as
	// pipeline.WriterLLM builds it: GLM on "none" writes its reasoning into
	// the answer (145k runes, 47% Latin).
	build := func(id, effort string) adkmodel.LLM {
		return openaicompat.NewFallback(openaicompat.New(key, id, base, opts(effort)...),
			openaicompat.New(key, fallback, base, opts("low")...), logger)
	}
	writer = build(scriptLiveEnv("NEBIUS_MODEL", "deepseek-ai/DeepSeek-V4-Flash-0731"), "none")
	judge = build(scriptLiveEnv("JUDGE_MODEL", "MiniMaxAI/MiniMax-M3"), "low")
	return writer, judge, logger
}

func scriptLiveEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
