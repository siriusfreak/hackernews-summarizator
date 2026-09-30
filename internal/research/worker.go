package research

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// QueueStore is the worker's queue and the digest lookup it needs;
// *postgres.Store implements it.
type QueueStore interface {
	ClaimResearch(ctx context.Context, lease time.Duration) (domain.ResearchRequest, bool, error)
	FinishResearch(ctx context.Context, source, externalID string, digestID int64) error
	FailResearch(ctx context.Context, source, externalID, errMsg string, retry bool, retryIn time.Duration) error
	ReleaseResearch(ctx context.Context, source, externalID string) error
	// StoryResearchDigest returns the story's deep dive, if one is stored.
	StoryResearchDigest(ctx context.Context, source, externalID string) (domain.Digest, bool, error)
}

// StoryReader loads the story to research, with its channel post id. A
// missing story is an error wrapping store.ErrNotFound.
type StoryReader interface {
	StoryByID(ctx context.Context, source, externalID string) (domain.Summary, error)
}

// Generator writes, stores and announces the deep dive; *digest.Generator
// implements it. The returned digest must be the stored one (ID set).
type Generator interface {
	RunStory(ctx context.Context, s domain.Summary) (domain.Digest, error)
}

// ButtonEditor replaces the button under a channel post; *telegram.Client
// implements it.
type ButtonEditor interface {
	SetPostButtonURL(ctx context.Context, messageID int64, text, url string) error
}

// ButtonText is the label of the link the post's research button turns into
// once the deep dive is out.
const ButtonText = "📖 Разбор"

// WorkerConfig tunes the worker. Zero fields take the defaults below.
type WorkerConfig struct {
	SiteBaseURL  string        // for a digest stored without a URL
	PollInterval time.Duration // queue poll between wake-ups (1m)
	JobTimeout   time.Duration // one research (30m)
	MaxAttempts  int           // attempts before a request fails for good (2)
	Backoff      time.Duration // wait after a failed attempt (10m)
}

// Worker defaults.
const (
	// defaultPollInterval: requests arrive with a Notify, so the poll only
	// picks up retries whose backoff ran out and requests recorded by
	// another replica. One cheap UPDATE that finds nothing.
	defaultPollInterval = time.Minute
	// defaultJobTimeout bounds one research: fetching the article and the
	// discussion, an outline, three sections with a web search and the
	// judge's check each, intro and outro. A live run (DeepSeek-V4-Flash
	// writing, MiniMax-M3 judging) took 3m10s from the press to done; the
	// margin covers the fallback model, provider slowdowns and slow fetches,
	// and still frees the queue for the day's other requests.
	defaultJobTimeout = 30 * time.Minute
	// defaultMaxAttempts: a second attempt covers a provider's bad minute;
	// one that fails twice is a story the pipeline cannot do (no material,
	// a page that cannot be fetched), and a third would only burn the cap.
	defaultMaxAttempts = 2
	// defaultBackoff lets a provider outage pass before the second attempt.
	defaultBackoff = 10 * time.Minute
	// leaseSlack is added to the job timeout to make a claim's lease, so the
	// lease outlasts the research and the writes after it. Should it still
	// run out (a frozen process), the request is claimed again as another
	// attempt, which first looks for the article the frozen one may have
	// stored.
	leaseSlack = 5 * time.Minute
	// saveTimeout bounds one state write, which also runs after shutdown.
	saveTimeout = 10 * time.Second
	// finishTries is how often the done write is tried. The deep dive is
	// already stored and announced when it runs, so a single failed write
	// (one DB blip) would leave the request "running" until its lease runs
	// out, ~30 minutes after a ~3-minute research: the site keeps polling
	// «Готовим разбор…» and the post keeps its callback button. The write is
	// an unconditional UPDATE, so repeating it after a timeout whose commit
	// landed anyway is harmless. As podcast.Worker retries SavePodcast.
	finishTries = 3
	// finishRetryStep is the wait before the second try; the third waits
	// twice as long.
	finishRetryStep = 2 * time.Second
	// buttonTimeout bounds the edit of the post's button.
	buttonTimeout = 20 * time.Second
	// maxJobsPerDrain stops a runaway loop (a store that never records
	// progress) from spinning; the next poll continues. The daily cap keeps
	// real queues far below it.
	maxJobsPerDrain = 20
)

// Worker researches the requested stories in the background, one at a time
// (the writer and the judge are shared with the feed, the daily digest and
// the podcast). It is a queue over the research requests: each is claimed
// with a lease, so replicas overlapping in a rolling update never research
// the same story twice, and a request whose worker died is claimed again when
// the lease runs out.
type Worker struct {
	cfg     WorkerConfig
	store   QueueStore
	stories StoryReader
	gen     Generator
	buttons ButtonEditor
	logger  *slog.Logger
	wake    chan struct{}
	now     func() time.Time
	sleep   func(time.Duration) // between tries of the done write; tests skip it
}

// NewWorker wires the worker. buttons may be nil (no Telegram): the deep dive
// is then only on the site.
func NewWorker(cfg WorkerConfig, st QueueStore, stories StoryReader, gen Generator, buttons ButtonEditor, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = defaultJobTimeout
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultMaxAttempts
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = defaultBackoff
	}
	return &Worker{
		cfg:     cfg,
		store:   st,
		stories: stories,
		gen:     gen,
		buttons: buttons,
		logger:  logger,
		wake:    make(chan struct{}, 1),
		now:     time.Now,
		sleep:   time.Sleep,
	}
}

// Notify wakes the worker for a new request. It never blocks, and wake-ups
// that arrive while one is pending coalesce into it: the Service calls it
// from the bot's polling loop and from HTTP handlers.
func (w *Worker) Notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run works the queue until ctx is done: at start, on every Notify and every
// poll interval, one request at a time, oldest first.
func (w *Worker) Run(ctx context.Context) {
	w.logger.Info("research: worker started", "poll", w.cfg.PollInterval, "job_timeout", w.cfg.JobTimeout,
		"max_attempts", w.cfg.MaxAttempts, "backoff", w.cfg.Backoff, "buttons", w.buttons != nil)
	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()
	for {
		w.drain(ctx)
		select {
		case <-ctx.Done():
			w.logger.Info("research: worker stopped")
			return
		case <-ticker.C:
		case <-w.wake:
		}
	}
}

// drain works due requests until none is left or progress cannot be recorded.
func (w *Worker) drain(ctx context.Context) {
	for range maxJobsPerDrain {
		if ctx.Err() != nil {
			return
		}
		req, ok, err := w.store.ClaimResearch(ctx, w.cfg.JobTimeout+leaseSlack)
		if err != nil {
			if ctx.Err() == nil {
				w.logger.Error("research: could not claim a request", "err", err)
			}
			return
		}
		if !ok {
			return
		}
		if !w.process(ctx, req) {
			return
		}
	}
}

// process researches one claimed request. It returns false when its outcome
// could not be recorded (or the worker is shutting down), so the caller
// stops instead of claiming on.
func (w *Worker) process(ctx context.Context, req domain.ResearchRequest) bool {
	log := w.logger.With("story", req.Source+":"+req.ExternalID, "attempt", req.Attempts,
		"via", req.RequestedVia, "requester", req.RequesterID)
	started := w.now()

	story, err := w.stories.StoryByID(ctx, req.Source, req.ExternalID)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return w.release(ctx, req, log)
	case errors.Is(err, store.ErrNotFound):
		// Requests are only taken for stored stories, and stories are never
		// deleted by the service: nothing to research, and nothing a retry
		// would change.
		return w.fail(ctx, req, fmt.Errorf("story is gone: %w", err), false, log)
	default:
		return w.retryOrFail(ctx, req, fmt.Errorf("load story: %w", err), log)
	}

	// An earlier attempt may have stored the article and failed afterwards
	// (its announcement, the done write, a worker that died): finish with
	// that article instead of paying for another, which would also collide
	// with it (one deep dive per story).
	d, found, err := w.store.StoryResearchDigest(ctx, req.Source, req.ExternalID)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return w.release(ctx, req, log)
	default:
		return w.retryOrFail(ctx, req, fmt.Errorf("look up an earlier deep dive: %w", err), log)
	}
	if found {
		log.Info("research: the deep dive is already stored; finishing with it", "digest_id", d.ID, "slug", d.Slug)
		if story.TelegramMsgID != 0 && d.AnnounceMessageID == 0 {
			// Not announced again on purpose: nothing tells "never announced"
			// (the run died between saving and replying) from "announced, but
			// the id was not stored", and the second would post a duplicate
			// reply. The post's button still becomes the link, and the
			// episode goes to the site only.
			log.Warn("research: the stored deep dive has no announcement under the post; not announcing again",
				"digest_id", d.ID, "post", story.TelegramMsgID)
		}
		return w.complete(ctx, req, d, story.TelegramMsgID, started, log)
	}
	if req.Attempts > w.cfg.MaxAttempts {
		// Claimed again after the lease of its last attempt ran out: that
		// attempt's worker died in the middle (OOM, a kill), and so may this
		// one on the same story.
		return w.fail(ctx, req, errors.New("the last attempt never finished (its worker died); giving up"), false, log)
	}

	log.Info("research: started", "title", story.Title, "post", story.TelegramMsgID)
	jobCtx, cancel := context.WithTimeout(ctx, w.cfg.JobTimeout)
	d, err = w.gen.RunStory(jobCtx, story)
	cancel()
	if err == nil && d.ID <= 0 {
		err = errors.New("the generator returned a digest that was not stored")
	}
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down is not the request's fault: give it back with
			// its attempt.
			return w.release(ctx, req, log)
		}
		// A run that failed after saving (an error on the way out) left its
		// article; that is the result, not a failure.
		if stored, ok, lerr := w.store.StoryResearchDigest(ctx, req.Source, req.ExternalID); lerr == nil && ok {
			log.Warn("research: the run failed after storing the deep dive; finishing with it",
				"digest_id", stored.ID, "err", err)
			return w.complete(ctx, req, stored, story.TelegramMsgID, started, log)
		}
		return w.retryOrFail(ctx, req, fmt.Errorf("research: %w", err), log)
	}
	return w.complete(ctx, req, d, story.TelegramMsgID, started, log)
}

// complete marks the request done and turns the story post's button into a
// link to the deep dive.
func (w *Worker) complete(ctx context.Context, req domain.ResearchRequest, d domain.Digest, postID int64, started time.Time, log *slog.Logger) bool {
	if err := w.finish(ctx, req, d.ID, log); err != nil {
		// The article is stored, so the next claim (once the lease runs
		// out) finds it and finishes without researching again.
		log.Error("research: the deep dive is stored but the request could not be marked done", "digest_id", d.ID, "err", err)
		return false
	}
	url := w.digestURL(d)
	log.Info("research: done", "digest_id", d.ID, "slug", d.Slug, "url", url, "title", d.Title,
		"took", w.now().Sub(started).Round(time.Second))

	if postID == 0 || w.buttons == nil {
		// No known channel post (older than the button, or requested from
		// the site): the deep dive is on the site only.
		return true
	}
	// Done even if this fails: the article is out and the podcast follows;
	// a press on the old button reports it done and re-applies the link.
	btnCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), buttonTimeout)
	defer cancel()
	if err := w.buttons.SetPostButtonURL(btnCtx, postID, ButtonText, url); err != nil {
		log.Warn("research: could not turn the post's button into a link", "message_id", postID, "err", err)
	}
	return true
}

// finish records the request done, with up to finishTries tries that each
// get their own timeout and survive shutdown (see finishTries). A request
// that is gone (store.ErrNotFound) is not tried again: no retry brings it
// back.
func (w *Worker) finish(ctx context.Context, req domain.ResearchRequest, digestID int64, log *slog.Logger) error {
	var err error
	for try := 1; try <= finishTries; try++ {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		err = w.store.FinishResearch(saveCtx, req.Source, req.ExternalID, digestID)
		cancel()
		if err == nil || errors.Is(err, store.ErrNotFound) || try == finishTries {
			return err
		}
		wait := time.Duration(try) * finishRetryStep
		log.Warn("research: could not mark the request done, trying again", "try", try, "retry_in", wait, "err", err)
		w.sleep(wait)
	}
	return err
}

// retryOrFail records a failed attempt: queued again after the backoff while
// attempts remain, failed for good after the last.
func (w *Worker) retryOrFail(ctx context.Context, req domain.ResearchRequest, err error, log *slog.Logger) bool {
	return w.fail(ctx, req, err, req.Attempts < w.cfg.MaxAttempts, log)
}

func (w *Worker) fail(ctx context.Context, req domain.ResearchRequest, cause error, retry bool, log *slog.Logger) bool {
	var retryIn time.Duration
	if retry {
		retryIn = w.cfg.Backoff
		log.Warn("research: attempt failed, will retry", "max_attempts", w.cfg.MaxAttempts, "retry_in", retryIn, "err", cause)
	} else {
		log.Error("research: giving up", "attempts", req.Attempts, "err", cause)
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return w.saved(w.store.FailResearch(saveCtx, req.Source, req.ExternalID, cause.Error(), retry, retryIn), log)
}

// release hands the request back, due now, without counting the attempt.
func (w *Worker) release(ctx context.Context, req domain.ResearchRequest, log *slog.Logger) bool {
	log.Info("research: interrupted, handing the request back")
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	w.saved(w.store.ReleaseResearch(saveCtx, req.Source, req.ExternalID), log)
	return false
}

// saved logs a failed state write and reports whether the queue may move on:
// the state was recorded, or the request is no longer this worker's.
func (w *Worker) saved(err error, log *slog.Logger) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrResearchNotRunning):
		log.Warn("research: the request was taken over or finished meanwhile; leaving it", "err", err)
		return true
	default:
		log.Error("research: could not save the request's state", "err", err)
		return false
	}
}

func (w *Worker) digestURL(d domain.Digest) string {
	if d.URL != "" {
		return d.URL
	}
	return strings.TrimRight(w.cfg.SiteBaseURL, "/") + "/digests/" + d.Slug
}
