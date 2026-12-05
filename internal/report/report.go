// Package report posts the feed report: one channel post, a few times a day,
// listing the stories summarized since the last one with their main idea,
// instead of a post per story as it comes.
package report

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/source"
)

// Store is the report's queue (the Postgres store).
type Store interface {
	ClaimReport(ctx context.Context) ([]domain.Summary, error)
	RequeueReport(ctx context.Context, stories []domain.Summary) error
	SetReportPost(ctx context.Context, messageID int64, stories []domain.Summary) error
}

// Publisher posts the report (*telegram.Client).
type Publisher interface {
	PublishReport(ctx context.Context, header string, stories []domain.Summary) ([]telegram.ReportPost, error)
}

// saveTimeout bounds the writes after the posts are out; they run past
// shutdown so a sent report is recorded.
const saveTimeout = 15 * time.Second

type Reporter struct {
	store Store
	pub   Publisher
	loc   *time.Location
	infos map[string]source.Info
	// classify sorts the stories into sections by meaning; nil = by source.
	classify Classifier
	logger   *slog.Logger

	// The report's episode (PodcastWith); nil digests = no episode.
	digests     DigestSaver
	notify      func()
	siteBaseURL string
}

// ClassifyWith sorts the report's stories into sections by what they are
// about.
func (r *Reporter) ClassifyWith(c Classifier) { r.classify = c }

// New builds the reporter; infos describe the sources by name, for the
// sections and the ranking (an unknown source is a discussion source with
// no reference score).
func New(st Store, pub Publisher, loc *time.Location, infos map[string]source.Info, logger *slog.Logger) *Reporter {
	if loc == nil {
		loc = time.UTC
	}
	return &Reporter{store: st, pub: pub, loc: loc, infos: infos, logger: logger}
}

// Run posts one report of everything awaiting it, as of now. Nothing waiting
// means no post. Stories whose post failed go back to the queue for the next
// report.
func (r *Reporter) Run(ctx context.Context, now time.Time) error {
	stories, err := r.store.ClaimReport(ctx)
	if err != nil {
		return err
	}
	if len(stories) == 0 {
		r.logger.Info("report: nothing new, no post")
		return nil
	}
	claimed := stories
	var cls Classification
	if r.classify != nil {
		var err error
		if cls, err = r.classify.Classify(ctx, stories); err != nil {
			r.logger.Warn("report: classification failed, sections by source", "classified", len(cls.Sections), "of", len(stories), "err", err)
		}
	}
	stories, sections := merge(stories, cls, r.infos)
	if folded := len(claimed) - len(stories); folded > 0 {
		r.logger.Info("report: stories about the same event folded together", "folded", folded)
	}
	order(stories, sections, r.infos)
	posts, pubErr := r.pub.PublishReport(ctx, Header(now.In(r.loc), len(stories)), stories)

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	sent := map[string]bool{}
	for _, p := range posts {
		all := withRelated(p.Stories)
		if err := r.store.SetReportPost(saveCtx, p.MessageID, all); err != nil {
			// The post is out; its stories just lose the reply target of
			// their deep dives and the keyboard refresh.
			r.logger.Error("report: posted but not recorded", "message_id", p.MessageID, "err", err)
		}
		for _, s := range all {
			sent[s.SourceName+"\x00"+s.StoryID] = true
		}
	}
	rest := slices.DeleteFunc(slices.Clone(claimed), func(s domain.Summary) bool { return sent[s.SourceName+"\x00"+s.StoryID] })
	if len(rest) > 0 {
		if err := r.store.RequeueReport(saveCtx, rest); err != nil {
			r.logger.Error("report: could not hand unposted stories back", "count", len(rest), "err", err)
		}
	}
	if len(posts) > 0 {
		var sent []domain.Summary
		for _, p := range posts {
			sent = append(sent, p.Stories...)
		}
		r.savePodcast(saveCtx, now, sent, posts[0].MessageID)
	}
	if pubErr != nil {
		return fmt.Errorf("report: %d of %d stories posted: %w", len(claimed)-len(rest), len(claimed), pubErr)
	}
	r.logger.Info("report published", "stories", len(claimed), "items", len(stories), "posts", len(posts))
	return nil
}

// Header is the report's first line: when, and how many stories.
func Header(now time.Time, n int) string {
	return fmt.Sprintf("<b>Что почитать · %d %s, %s</b>\n%d %s",
		now.Day(), monthsGenitive[now.Month()-1], now.Format("15:04"),
		n, telegram.RuPlural(n, "новая история", "новые истории", "новых историй"))
}

var monthsGenitive = [...]string{"января", "февраля", "марта", "апреля", "мая", "июня",
	"июля", "августа", "сентября", "октября", "ноября", "декабря"}
