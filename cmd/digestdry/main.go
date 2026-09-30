// Command digestdry generates one digest and prints it WITHOUT posting to
// Telegram or recording it in the database. Use it to eyeball the article
// before a scheduled run goes live in the channel.
//
//	DATABASE_URL=postgres://... go run ./cmd/digestdry
//
// With -story it writes the deep dive into one story instead ("Разбор и
// подкаст"), the story read from a fixture file (no database at all) or, read
// only, from DATABASE_URL:
//
//	NEBIUS_API_KEY=... TAVILY_API_KEY=... go run ./cmd/digestdry \
//	  -story hackernews:49883471 -fixture stories.json [-out article.txt]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/digest"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/store/postgres"

	adkmodel "google.golang.org/adk/model"
)

// noopPublisher stands in for Telegram so a dry run can't touch the channel.
type noopPublisher struct{ logger *slog.Logger }

func (n noopPublisher) PublishDigest(ctx context.Context, text string) (int64, error) {
	n.logger.Info("DRY RUN: would post to Telegram", "text", text)
	return 0, nil
}

func (n noopPublisher) Pin(ctx context.Context, messageID int64) error {
	n.logger.Info("DRY RUN: would pin the announcement")
	return nil
}

func (n noopPublisher) AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error) {
	n.logger.Info("DRY RUN: would reply in Telegram", "reply_to", replyTo, "text", html)
	return 0, nil
}

// dryStore reads normally but never records the digest: a recorded run would
// make the scheduler think today's digest already went out and skip the real
// one. The embedded store is nil for a story from a fixture: RunStory reads
// nothing through it, and the reads a daily run makes are guarded below.
type dryStore struct {
	*postgres.Store
	logger *slog.Logger
	out    string // also write the article here; "" = stdout only
}

var errNoDatabase = errors.New("digestdry: this mode has no database")

func (d dryStore) RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error) {
	if d.Store == nil {
		return nil, errNoDatabase
	}
	return d.Store.RecentSummaries(ctx, since, until, limit)
}

func (d dryStore) LastDigestAt(ctx context.Context) (time.Time, bool, error) {
	if d.Store == nil {
		return time.Time{}, false, errNoDatabase
	}
	return d.Store.LastDigestAt(ctx)
}

// SaveDigest returns id 0: nothing was stored, so there is no row for later
// steps to point at.
func (d dryStore) SaveDigest(ctx context.Context, dg domain.Digest) (int64, error) {
	d.logger.Info("DRY RUN: not recording digest", "title", dg.Title, "url", dg.URL, "kind", dg.Kind,
		"words", len(strings.Fields(dg.Article)), "sources", len(dg.Sources))
	// Print the article so a dry run can be read end to end.
	fmt.Fprintln(os.Stdout, "\n----- DIGEST ARTICLE -----\n"+dg.Title+"\n\n"+dg.Article+"\n----- END -----")
	if d.out != "" {
		if err := os.WriteFile(d.out, []byte(dg.Title+"\n\n"+dg.Article+"\n"), 0o644); err != nil {
			d.logger.Error("DRY RUN: could not write the article", "file", d.out, "err", err)
		}
	}
	return 0, nil
}

// SetDigestAnnouncement shadows the embedded store's version, which writes to
// the database: a dry run records nothing.
func (d dryStore) SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error {
	d.logger.Info("DRY RUN: not recording announcement", "digest_id", digestID, "message_id", messageID)
	return nil
}

// SlugTaken always reports free: a dry run must not consume a real slug.
func (d dryStore) SlugTaken(ctx context.Context, slug string) (bool, error) { return false, nil }

func main() {
	story := flag.String("story", "", `write the deep dive into one story, "source:id" (e.g. hackernews:49883471)`)
	fixture := flag.String("fixture", "", "with -story: read the story from this JSON file (an array of stories) instead of DATABASE_URL")
	out := flag.String("out", "", "also write the article to this file")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// The tools' config: a dry run never posts, so it needs no Telegram secrets.
	cfg, err := config.LoadForTools()
	if err != nil {
		logger.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	st := dryStore{logger: logger, out: *out}
	var s domain.Summary
	switch {
	case *story == "" && *fixture != "":
		logger.Error("-fixture needs -story")
		os.Exit(2)
	case *story == "":
		// The daily digest reads the day's summaries.
		pg, err := postgres.NewStore(ctx, cfg.DatabaseURL)
		if err != nil {
			logger.Error("store", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		st.Store = pg
	default:
		source, id, ok := strings.Cut(*story, ":")
		if !ok || source == "" || id == "" {
			logger.Error(`-story must be "source:id"`, "got", *story)
			os.Exit(2)
		}
		if s, err = loadStory(ctx, cfg.DatabaseURL, *fixture, source, id); err != nil {
			logger.Error("story", "err", err)
			os.Exit(1)
		}
	}

	// Mirror the production digest wiring so a dry run exercises the real config.
	opts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	// Mirror production, fallback included, so a dry run exercises the same path.
	withFallback := func(id string) adkmodel.LLM {
		primary := openaicompat.New(cfg.NebiusAPIKey, id, cfg.NebiusBaseURL, opts...)
		if cfg.FallbackModel == "" {
			return primary
		}
		return openaicompat.NewFallback(primary,
			openaicompat.New(cfg.NebiusAPIKey, cfg.FallbackModel, cfg.NebiusBaseURL, opts...), logger)
	}

	llm := withFallback(cfg.NebiusModel)
	var tv *tavily.Client
	if cfg.TavilyAPIKey != "" {
		tv = tavily.NewClient(cfg.TavilyAPIKey, logger)
	} else {
		logger.Warn("TAVILY_API_KEY is not set: no web research, and a deep dive gets no fresh article or discussion")
	}

	judge := withFallback(cfg.JudgeModel)

	gen := digest.New(llm, judge, tv, st, noopPublisher{logger}, cfg.SummaryLanguage, cfg.SiteBaseURL, cfg.TelegramIVRHash, logger)

	if *story != "" {
		start := time.Now()
		d, err := gen.RunStory(ctx, s)
		if err != nil {
			logger.Error("story research failed", "err", err)
			os.Exit(1)
		}
		logger.Info("story research done", "slug", d.Slug, "title", d.Title, "words", len(strings.Fields(d.Article)),
			"sources", len(d.Sources), "elapsed", time.Since(start).Round(time.Second).String())
		return
	}

	until := time.Now()
	since := until.Add(-24 * time.Hour)
	if err := gen.Run(ctx, since, until); err != nil {
		logger.Error("digest run failed", "err", err)
		os.Exit(1)
	}
}

// fixtureStory is one entry of a fixture file, in the shape the stories were
// exported from processed_stories.
type fixtureStory struct {
	SourceName    string    `json:"source_name"`
	ExternalID    string    `json:"external_id"`
	Title         string    `json:"title"`
	ArticleURL    string    `json:"article_url"`
	DiscussURL    string    `json:"discuss_url"`
	Summary       string    `json:"summary"`
	Score         int       `json:"score"`
	NumComments   int       `json:"num_comments"`
	Tags          []string  `json:"tags"`
	ProcessedAt   time.Time `json:"processed_at"`
	TelegramMsgID int64     `json:"tg_message_id"`
}

// loadStory reads the story from the fixture file, or else from the database
// over a read-only connection: a dry run must not migrate or write to it, so
// it reads with StoryForDryRun, which works before the research migration.
func loadStory(ctx context.Context, databaseURL, fixture, source, id string) (domain.Summary, error) {
	if fixture == "" {
		pg, err := postgres.OpenReadOnly(ctx, databaseURL)
		if err != nil {
			return domain.Summary{}, err
		}
		defer pg.Close()
		return pg.StoryForDryRun(ctx, source, id)
	}
	raw, err := os.ReadFile(fixture)
	if err != nil {
		return domain.Summary{}, err
	}
	var stories []fixtureStory
	if err := json.Unmarshal(raw, &stories); err != nil {
		return domain.Summary{}, fmt.Errorf("parse %s: %w", fixture, err)
	}
	for _, f := range stories {
		if f.SourceName == source && f.ExternalID == id {
			return domain.Summary{
				StoryID:       f.ExternalID,
				SourceName:    f.SourceName,
				Title:         f.Title,
				ArticleURL:    f.ArticleURL,
				DiscussURL:    f.DiscussURL,
				Text:          f.Summary,
				Tags:          f.Tags,
				Score:         f.Score,
				NumComments:   f.NumComments,
				GeneratedAt:   f.ProcessedAt,
				TelegramMsgID: f.TelegramMsgID,
			}, nil
		}
	}
	return domain.Summary{}, fmt.Errorf("no story %s:%s in %s", source, id, fixture)
}
