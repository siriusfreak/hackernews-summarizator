package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"hackernews-summarizator/internal/domain"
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
	// lastPoll is when each source was last asked, for its Info().Interval.
	lastPoll map[string]time.Time
	now      func() time.Time
}

// Merger finds a story another source already brought and records the new
// post as one more discussion of it (the Postgres store). A store without
// it summarizes every post on its own.
type Merger interface {
	StoryByURL(ctx context.Context, articleURL string) (source, externalID string, ok bool, err error)
	AddDiscussion(ctx context.Context, source, externalID string, d domain.Discussion) (resurfaced bool, err error)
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
		lastPoll:   map[string]time.Time{},
		now:        time.Now,
	}
}

// merge records story as one more discussion of the stored story with the
// same article, when there is one: the article is summarized once, and the
// report shows every place that discusses it. false = no such story (or no
// Merger, or a lookup error: summarizing twice beats losing the post).
func (o *Orchestrator) merge(ctx context.Context, story domain.Story) bool {
	m, ok := o.store.(Merger)
	if !ok || story.URL == "" {
		return false
	}
	src, id, found, err := m.StoryByURL(ctx, story.URL)
	if err != nil {
		o.logger.Warn("merge: lookup failed, summarizing on its own", "story", story.ExternalID, "err", err)
		return false
	}
	if !found {
		return false
	}
	resurfaced, err := m.AddDiscussion(ctx, src, id, domain.Discussion{
		Source: story.SourceName, ExternalID: story.ExternalID, URL: story.DiscussURL,
		Score: story.Score, NumComments: story.NumComments,
	})
	if err != nil {
		o.logger.Warn("merge: could not record the discussion, summarizing on its own", "story", story.ExternalID, "err", err)
		return false
	}
	o.logger.Info("story merged into one from another source", "source", story.SourceName, "id", story.ExternalID,
		"into", src+"/"+id, "title", story.Title, "resurfaced", resurfaced)
	return true
}

func (o *Orchestrator) Run(ctx context.Context) error {
	for _, src := range o.sources {
		info := source.InfoOf(src)
		if last, ok := o.lastPoll[info.Name]; ok && info.Interval > 0 && o.now().Sub(last) < info.Interval {
			continue
		}
		o.lastPoll[info.Name] = o.now()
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

			if merged := o.merge(ctx, story); merged {
				continue
			}

			o.logger.Info("processing story", "source", story.SourceName, "id", story.ExternalID, "title", story.Title)

			fetch := story
			if story.SkipComments {
				fetch.DiscussURL = ""
			}
			content, err := o.fetcher.Fetch(ctx, fetch)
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
