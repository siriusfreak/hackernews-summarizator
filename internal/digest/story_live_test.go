package digest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/digest"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/podcast/pipeline"
	"hackernews-summarizator/internal/textguard"
)

// TestLiveStoryResearch writes the deep dive into one real story with the
// production models and Tavily, then the podcast script of it with the story
// framing. Nothing is stored or posted: the store and the publisher are
// fakes. Opt-in: it costs real tokens and searches and takes 5–15 minutes.
//
//	RESEARCH_LIVE=1 LLM_API_KEY=… TAVILY_API_KEY=… RESEARCH_FIXTURE=stories.json \
//	  [RESEARCH_STORY=hackernews:49883471] [RESEARCH_LIVE_OUT=article.txt] [PODCAST_LIVE_OUT=script.txt] \
//	  go test -run TestLiveStoryResearch -timeout 45m -v ./internal/digest/
//
// PODCAST_LIVE=1 works as well as RESEARCH_LIVE=1.
func TestLiveStoryResearch(t *testing.T) {
	if os.Getenv("RESEARCH_LIVE") != "1" && os.Getenv("PODCAST_LIVE") != "1" {
		t.Skip("set RESEARCH_LIVE=1 to call the real models and Tavily")
	}
	cfg, err := config.LoadForTools()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TavilyAPIKey == "" {
		t.Fatal("TAVILY_API_KEY is not set")
	}
	fixture := os.Getenv("RESEARCH_FIXTURE")
	if fixture == "" {
		t.Fatal("RESEARCH_FIXTURE (a JSON array of exported stories) is not set")
	}
	storyRef := os.Getenv("RESEARCH_STORY")
	if storyRef == "" {
		storyRef = "hackernews:49883471"
	}
	s := liveFixtureStory(t, fixture, storyRef)
	// The fixture has no channel post; a made-up one exercises the announcement.
	s.TelegramMsgID = 12345

	rec := flagRecorder{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}), &flagCounter{}}
	logger := slog.New(rec)

	// The digest's models as cmd/summarizator builds them.
	opts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	withFallback := func(id string) adkmodel.LLM {
		primary := openaicompat.New(cfg.OpenAIAPIKey, id, cfg.OpenAIBaseURL, opts...)
		if cfg.OpenAIFallbackModel == "" {
			return primary
		}
		return openaicompat.NewFallback(primary, openaicompat.New(cfg.OpenAIAPIKey, cfg.OpenAIFallbackModel, cfg.OpenAIBaseURL, opts...), logger)
	}
	llm, judge := withFallback(cfg.OpenAIModel), withFallback(cfg.OpenAIJudgeModel)

	st := &liveStore{}
	pub := &livePublisher{}
	gen := digest.New(llm, judge, tavily.NewClient(cfg.TavilyAPIKey, logger), st, pub, cfg.SummaryLanguage,
		"https://digest.example", "", logger)
	gen.OnPublished(func() {}) // as with the podcast on: the announcement promises the episode

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	start := time.Now()
	d, err := gen.RunStory(ctx, s)
	researchTime := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	words := len(strings.Fields(d.Article))
	if out := os.Getenv("RESEARCH_LIVE_OUT"); out != "" {
		body := fmt.Sprintf("%s\n\n%s\n\n## Источники\n", d.Title, d.Article)
		for _, src := range d.Sources {
			body += fmt.Sprintf("- %s — %s\n", src.Title, src.URL)
		}
		body += "\n## Анонс в канале (HTML)\n" + pub.html + "\n"
		if err := os.WriteFile(out, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("research: %q, %d words, %d sources, %s", d.Title, words, len(d.Sources), researchTime.Round(time.Second))
	t.Logf("grounding: %d flags kept (%d rewrites), %d dropped as uncheckable; kept: %q",
		rec.kept, rec.rewrites, rec.dropped, rec.claims)
	t.Logf("announcement: %s", pub.html)

	if d.Kind != domain.DigestStory || d.Slug != "story-"+strings.ReplaceAll(storyRef, ":", "-") {
		t.Errorf("digest kind %q slug %q", d.Kind, d.Slug)
	}
	if n := strings.Count(d.Article, "\n## "); n != 4 || !strings.Contains(d.Article, "## Что это значит дальше") {
		t.Errorf("article has %d \"## \" headings, want 3 sections and the outro", n)
	}
	if words < 900 || words > 2600 {
		t.Errorf("article is %d words, far from the ~1500 target", words)
	}
	if textguard.HasForeignScript(d.Article) {
		t.Error("article contains CJK")
	}
	if !strings.HasPrefix(pub.html, "📖 Разбор\n<b>") || pub.replyTo != 12345 {
		t.Errorf("announcement %q in reply to %d", pub.html, pub.replyTo)
	}

	// The podcast writer as the service builds it (pipeline.Build).
	show, err := pipeline.ShowFrom(cfg)
	if err != nil {
		t.Fatal(err)
	}
	w := podcast.NewWriter(pipeline.WriterLLM(cfg, logger), judge, show, cfg.SummaryLanguage, logger,
		podcast.WithLocation(cfg.DigestLocation))
	d.PublishedAt = time.Now()
	script, ws, err := w.WriteWithStats(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("PODCAST_LIVE_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(script.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("script: %d turns, %d runes (~%.1f min), %s; stats %+v", ws.Turns, ws.Runes, float64(ws.Runes)/754,
		ws.Elapsed.Round(time.Second), ws)

	text := script.String()
	if len(script.Segments) != 5 {
		t.Errorf("segments = %d, want opening + 3 sections + closing", len(script.Segments))
	}
	// «разбор одной истории», «разбираем одну историю»: the opening
	// announces one story, not a review of the day.
	var opening strings.Builder
	for _, turn := range script.Segments[0].Turns {
		opening.WriteString(strings.ToLower(turn.Text) + "\n")
	}
	if !strings.Contains(opening.String(), "разб") {
		t.Errorf("the opening does not announce a deep dive:\n%s", opening.String())
	}
	for _, bad := range []string{"вечерний выпуск", "утренний выпуск", "до завтрашнего утра", "до вечера"} {
		if strings.Contains(text, bad) {
			t.Errorf("the story episode says %q", bad)
		}
	}
}

func liveFixtureStory(t *testing.T, path, ref string) domain.Summary {
	t.Helper()
	source, id, _ := strings.Cut(ref, ":")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stories []struct {
		SourceName  string    `json:"source_name"`
		ExternalID  string    `json:"external_id"`
		Title       string    `json:"title"`
		ArticleURL  string    `json:"article_url"`
		DiscussURL  string    `json:"discuss_url"`
		Summary     string    `json:"summary"`
		Score       int       `json:"score"`
		NumComments int       `json:"num_comments"`
		Tags        []string  `json:"tags"`
		ProcessedAt time.Time `json:"processed_at"`
	}
	if err := json.Unmarshal(raw, &stories); err != nil {
		t.Fatal(err)
	}
	for _, f := range stories {
		if f.SourceName == source && f.ExternalID == id {
			return domain.Summary{StoryID: f.ExternalID, SourceName: f.SourceName, Title: f.Title,
				ArticleURL: f.ArticleURL, DiscussURL: f.DiscussURL, Text: f.Summary, Tags: f.Tags,
				Score: f.Score, NumComments: f.NumComments, GeneratedAt: f.ProcessedAt}
		}
	}
	t.Fatalf("no story %s in %s", ref, path)
	return domain.Summary{}
}

type liveStore struct{ saved domain.Digest }

func (s *liveStore) RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error) {
	return nil, nil
}
func (s *liveStore) SaveDigest(ctx context.Context, d domain.Digest) (int64, error) {
	s.saved = d
	return 1, nil
}
func (s *liveStore) SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error {
	return nil
}
func (s *liveStore) SlugTaken(ctx context.Context, slug string) (bool, error) { return false, nil }
func (s *liveStore) LastDigestAt(ctx context.Context) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

type livePublisher struct {
	replyTo int64
	html    string
}

func (p *livePublisher) PublishDigest(ctx context.Context, text string) (int64, error) { return 0, nil }
func (p *livePublisher) Pin(ctx context.Context, messageID int64) error                { return nil }
func (p *livePublisher) AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error) {
	p.replyTo, p.html = replyTo, html
	return 2, nil
}

// flagCounter counts what the grounding check flagged, from the log.
type flagCounter struct {
	mu                      sync.Mutex
	kept, dropped, rewrites int
	claims                  []string
}

func (c *flagCounter) count(rec slog.Record) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec.Attrs(func(a slog.Attr) bool {
		switch {
		case rec.Message == "digest: removing ungrounded claims" && a.Key == "count":
			c.rewrites++
			c.kept += int(a.Value.Int64())
		case rec.Message == "digest: removing ungrounded claims" && a.Key == "claims":
			if cs, ok := a.Value.Any().([]string); ok {
				c.claims = append(c.claims, cs...)
			}
		case rec.Message == "digest: ignoring flags without checkable specifics" && a.Key == "dropped":
			c.dropped += int(a.Value.Int64())
		}
		return true
	})
}

// flagRecorder passes every record on and feeds the counter; loggers
// derived with With share it.
type flagRecorder struct {
	slog.Handler
	*flagCounter
}

func (r flagRecorder) Handle(ctx context.Context, rec slog.Record) error {
	r.count(rec)
	return r.Handler.Handle(ctx, rec)
}

func (r flagRecorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	return flagRecorder{r.Handler.WithAttrs(attrs), r.flagCounter}
}

func (r flagRecorder) WithGroup(name string) slog.Handler {
	return flagRecorder{r.Handler.WithGroup(name), r.flagCounter}
}
