package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"hackernews-summarizator/internal/fetcher"
	"hackernews-summarizator/internal/publisher"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/store"
	"hackernews-summarizator/internal/summarizer"
)

// pauseBetweenPosts spaces the channel posts of one run: Telegram throttles
// a bot that posts to a channel in bursts.
const pauseBetweenPosts = 3 * time.Second

type Orchestrator struct {
	sources    []source.NewsSource
	fetcher    fetcher.ContentFetcher
	summarizer summarizer.Summarizer
	publisher  publisher.Publisher
	store      store.Store
	topN       int
	logger     *slog.Logger
	pause      time.Duration // pauseBetweenPosts; shortened in tests
	// queue stores new stories for the feed report instead of posting each
	// (QueueForReport).
	queue bool
}

// QueueForReport makes Run store each new story awaiting the feed report
// rather than post it: the report lists them a few times a day.
func (o *Orchestrator) QueueForReport() { o.queue = true }

func New(
	sources []source.NewsSource,
	f fetcher.ContentFetcher,
	s summarizer.Summarizer,
	p publisher.Publisher,
	st store.Store,
	topN int,
	logger *slog.Logger,
) *Orchestrator {
	return &Orchestrator{
		sources:    sources,
		fetcher:    f,
		summarizer: s,
		publisher:  p,
		store:      st,
		topN:       topN,
		logger:     logger,
		pause:      pauseBetweenPosts,
	}
}

func (o *Orchestrator) Run(ctx context.Context) error {
	for _, src := range o.sources {
		stories, err := src.TopStories(ctx, o.topN)
		if err != nil {
			o.logger.Error("failed to fetch stories", "source", src.Name(), "err", err)
			continue
		}

		o.logger.Info("fetched stories", "source", src.Name(), "count", len(stories))

		for _, story := range stories {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			processed, err := o.store.IsProcessed(ctx, story.SourceName, story.ExternalID)
			if err != nil {
				o.logger.Error("store check failed", "story", story.ExternalID, "err", err)
				continue
			}
			if processed {
				o.logger.Debug("story already processed", "id", story.ExternalID, "title", story.Title)
				continue
			}

			o.logger.Info("processing story", "id", story.ExternalID, "title", story.Title)

			content, err := o.fetcher.Fetch(ctx, story)
			if err != nil {
				o.logger.Error("fetch content failed", "story", story.ExternalID, "err", err)
				continue
			}

			summary, err := o.summarizer.Summarize(ctx, story, content)
			if err != nil {
				o.logger.Error("summarize failed", "story", story.ExternalID, "err", err)
				continue
			}

			if o.queue {
				summary.AwaitingReport = true
				if err := o.store.MarkProcessed(ctx, summary); err != nil {
					o.logger.Error("mark processed failed", "story", story.ExternalID, "err", err)
					continue
				}
				o.logger.Info("story queued for the report", "id", story.ExternalID, "title", story.Title)
				continue
			}

			msgID, err := o.publisher.Publish(ctx, summary)
			if err != nil {
				o.logger.Error("publish failed", "story", story.ExternalID, "err", err)
				continue
			}
			// The post is out: record the story even without its id (0 =
			// unknown), or the next run would post it again. Without the id
			// its deep dive lives on the site only.
			summary.TelegramMsgID = msgID
			if msgID == 0 {
				o.logger.Warn("published without a message id; the story's deep dive will not reply to its post",
					"story", story.ExternalID)
			}

			if err := o.store.MarkProcessed(ctx, summary); err != nil {
				o.logger.Error("mark processed failed", "story", story.ExternalID, "err", err)
				continue
			}

			o.logger.Info("story published", "id", story.ExternalID, "title", story.Title, "message_id", msgID)

			// Cut short by shutdown; the loop's check then returns.
			select {
			case <-ctx.Done():
			case <-time.After(o.pause):
			}
		}
	}
	return nil
}
