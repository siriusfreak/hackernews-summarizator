// Command digestdry generates one digest and prints it WITHOUT posting to
// Telegram or recording it in the database. Use it to eyeball the article
// before a scheduled run goes live in the channel.
//
//	DATABASE_URL=postgres://... go run ./cmd/digestdry
package main

import (
	"context"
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

// dryStore reads normally but never records the digest: a recorded run would
// make the scheduler think today's digest already went out and skip the real one.
type dryStore struct {
	*postgres.Store
	logger *slog.Logger
}

// SaveDigest returns id 0: nothing was stored, so there is no row for later
// steps to point at.
func (d dryStore) SaveDigest(ctx context.Context, dg domain.Digest) (int64, error) {
	d.logger.Info("DRY RUN: not recording digest", "title", dg.Title, "url", dg.URL,
		"words", len(strings.Fields(dg.Article)), "sources", len(dg.Sources))
	// Print the article so a dry run can be read end to end.
	fmt.Fprintln(os.Stdout, "\n----- DIGEST ARTICLE -----\n"+dg.Article+"\n----- END -----")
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
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	st, err := postgres.NewStore(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("store", "err", err)
		os.Exit(1)
	}
	defer st.Close()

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
	tv := tavily.NewClient(cfg.TavilyAPIKey, logger)

	judge := withFallback(cfg.JudgeModel)

	gen := digest.New(llm, judge, tv, dryStore{st, logger}, noopPublisher{logger}, cfg.SummaryLanguage, cfg.SiteBaseURL, cfg.TelegramIVRHash, logger)

	until := time.Now()
	since := until.Add(-24 * time.Hour)
	if err := gen.Run(ctx, since, until); err != nil {
		logger.Error("digest run failed", "err", err)
		os.Exit(1)
	}
}
