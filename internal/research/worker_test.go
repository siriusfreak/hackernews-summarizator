package research

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store"
)

// fakeQueue hands out the scripted claims in order and records every write.
type fakeQueue struct {
	mu        sync.Mutex
	claims    []domain.ResearchRequest
	claimErr  error
	leases    []time.Duration
	digests   map[string]domain.Digest // stored deep dives by "source:id"
	digestErr error

	finishErr, failErr, releaseErr error
	// finishFails makes only the first finishFails done writes return
	// finishErr (0: all of them do).
	finishFails int
	finishTries int
	finished    []finishCall
	failed      []failCall
	released    []string
}

type finishCall struct {
	story    string
	digestID int64
}

type failCall struct {
	story   string
	msg     string
	retry   bool
	retryIn time.Duration
}

func key(source, id string) string { return source + ":" + id }

func (q *fakeQueue) ClaimResearch(_ context.Context, lease time.Duration) (domain.ResearchRequest, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.leases = append(q.leases, lease)
	if q.claimErr != nil {
		return domain.ResearchRequest{}, false, q.claimErr
	}
	if len(q.claims) == 0 {
		return domain.ResearchRequest{}, false, nil
	}
	r := q.claims[0]
	q.claims = q.claims[1:]
	return r, true, nil
}

func (q *fakeQueue) add(r domain.ResearchRequest) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims = append(q.claims, r)
}

func (q *fakeQueue) FinishResearch(_ context.Context, source, externalID string, digestID int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finishTries++
	if q.finishErr != nil && (q.finishFails == 0 || q.finishTries <= q.finishFails) {
		return q.finishErr
	}
	q.finished = append(q.finished, finishCall{key(source, externalID), digestID})
	return nil
}

func (q *fakeQueue) FailResearch(_ context.Context, source, externalID, errMsg string, retry bool, retryIn time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failed = append(q.failed, failCall{key(source, externalID), errMsg, retry, retryIn})
	return q.failErr
}

func (q *fakeQueue) ReleaseResearch(_ context.Context, source, externalID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.released = append(q.released, key(source, externalID))
	return q.releaseErr
}

func (q *fakeQueue) StoryResearchDigest(_ context.Context, source, externalID string) (domain.Digest, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.digestErr != nil {
		return domain.Digest{}, false, q.digestErr
	}
	d, ok := q.digests[key(source, externalID)]
	return d, ok, nil
}

func (q *fakeQueue) store(d domain.Digest) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.digests == nil {
		q.digests = map[string]domain.Digest{}
	}
	q.digests[key(d.StorySource, d.StoryExternalID)] = d
}

type fakeStories struct {
	stories map[string]domain.Summary
	err     error
}

func (f fakeStories) StoryByID(_ context.Context, source, externalID string) (domain.Summary, error) {
	if f.err != nil {
		return domain.Summary{}, f.err
	}
	s, ok := f.stories[key(source, externalID)]
	if !ok {
		return domain.Summary{}, fmt.Errorf("story %s/%s: %w", source, externalID, store.ErrNotFound)
	}
	return s, nil
}

// fakeGenerator runs fn, or stores a digest for the story and returns it.
type fakeGenerator struct {
	q        *fakeQueue
	fn       func(ctx context.Context, s domain.Summary) (domain.Digest, error)
	calls    atomic.Int32
	active   atomic.Int32
	maxAlive atomic.Int32
	nextID   atomic.Int64
	stories  []string
	delay    time.Duration
	mu       sync.Mutex
}

func (g *fakeGenerator) RunStory(ctx context.Context, s domain.Summary) (domain.Digest, error) {
	g.calls.Add(1)
	n := g.active.Add(1)
	defer g.active.Add(-1)
	for {
		m := g.maxAlive.Load()
		if n <= m || g.maxAlive.CompareAndSwap(m, n) {
			break
		}
	}
	g.mu.Lock()
	g.stories = append(g.stories, key(s.SourceName, s.StoryID))
	g.mu.Unlock()
	time.Sleep(g.delay)
	if g.fn != nil {
		return g.fn(ctx, s)
	}
	d := domain.Digest{
		ID: 100 + g.nextID.Add(1), Slug: "story-" + s.SourceName + "-" + s.StoryID, Title: "Разбор " + s.Title,
		URL: "https://digest.example/digests/story-" + s.SourceName + "-" + s.StoryID, Kind: domain.DigestStory,
		StorySource: s.SourceName, StoryExternalID: s.StoryID,
	}
	g.q.store(d)
	return d, nil
}

type buttonCall struct {
	msgID     int64
	text, url string
}

type fakeButtons struct {
	mu    sync.Mutex
	calls []buttonCall
	err   error
}

func (b *fakeButtons) SetPostButtonURL(_ context.Context, messageID int64, text, url string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, buttonCall{messageID, text, url})
	return b.err
}

// harness is a worker over fakes: stories hn:1 (post 501), hn:2 (post 502)
// and hn:3 (no post).
type harness struct {
	q       *fakeQueue
	stories fakeStories
	gen     *fakeGenerator
	buttons *fakeButtons
	w       *Worker
	sleeps  []time.Duration // the waits between tries of the done write
}

func newHarness(t *testing.T, cfg WorkerConfig) *harness {
	t.Helper()
	q := &fakeQueue{}
	h := &harness{
		q: q,
		stories: fakeStories{stories: map[string]domain.Summary{
			"hn:1": {SourceName: "hn", StoryID: "1", Title: "One", TelegramMsgID: 501},
			"hn:2": {SourceName: "hn", StoryID: "2", Title: "Two", TelegramMsgID: 502},
			"hn:3": {SourceName: "hn", StoryID: "3", Title: "Three"},
		}},
		gen:     &fakeGenerator{q: q},
		buttons: &fakeButtons{},
	}
	if cfg.SiteBaseURL == "" {
		cfg.SiteBaseURL = "https://digest.example/"
	}
	h.w = NewWorker(cfg, q, h.stories, h.gen, h.buttons, quietLogger())
	h.w.sleep = func(d time.Duration) { h.sleeps = append(h.sleeps, d) }
	return h
}

func (h *harness) rebuild(cfg WorkerConfig) {
	if cfg.SiteBaseURL == "" {
		cfg.SiteBaseURL = "https://digest.example/"
	}
	h.w = NewWorker(cfg, h.q, h.stories, h.gen, h.buttons, quietLogger())
	h.w.sleep = func(d time.Duration) { h.sleeps = append(h.sleeps, d) }
}

func request(id string, attempts int) domain.ResearchRequest {
	return domain.ResearchRequest{Source: "hn", ExternalID: id, Status: domain.ResearchRunning, Attempts: attempts,
		RequestedVia: domain.ResearchViaTelegram, RequesterID: 7}
}

func TestWorkerResearchesAndLinksThePost(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.add(request("1", 1))
	h.w.drain(context.Background())

	if h.gen.calls.Load() != 1 {
		t.Fatalf("generator ran %d times, want 1", h.gen.calls.Load())
	}
	if len(h.q.finished) != 1 || h.q.finished[0] != (finishCall{"hn:1", 101}) {
		t.Errorf("finished %+v, want hn:1 with digest 101", h.q.finished)
	}
	want := buttonCall{501, "📖 Разбор", "https://digest.example/digests/story-hn-1"}
	if len(h.buttons.calls) != 1 || h.buttons.calls[0] != want {
		t.Errorf("button edits %+v, want [%+v]", h.buttons.calls, want)
	}
	if len(h.q.failed) != 0 || len(h.q.released) != 0 {
		t.Errorf("failed %+v released %+v", h.q.failed, h.q.released)
	}
	if len(h.q.leases) == 0 || h.q.leases[0] != defaultJobTimeout+leaseSlack {
		t.Errorf("lease %v, want the job timeout plus slack (%v)", h.q.leases, defaultJobTimeout+leaseSlack)
	}
}

// A story without a known channel post (older than the button, or asked for
// on the site) is researched for the site only.
func TestWorkerSiteOnlyStory(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.add(request("3", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 1 || len(h.buttons.calls) != 0 {
		t.Errorf("finished %+v, button edits %+v; want done with no edit", h.q.finished, h.buttons.calls)
	}

	// No Telegram at all.
	h = newHarness(t, WorkerConfig{})
	h.w = NewWorker(WorkerConfig{}, h.q, h.stories, h.gen, nil, quietLogger())
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 1 {
		t.Errorf("finished %+v without a button editor", h.q.finished)
	}
}

func TestWorkerLinkFromSlugWhenTheDigestHasNoURL(t *testing.T) {
	h := newHarness(t, WorkerConfig{SiteBaseURL: "https://site.example/"})
	h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) {
		return domain.Digest{ID: 9, Slug: "story-hn-1"}, nil
	}
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if len(h.buttons.calls) != 1 || h.buttons.calls[0].url != "https://site.example/digests/story-hn-1" {
		t.Errorf("button edits %+v", h.buttons.calls)
	}
}

func TestWorkerRetriesThenGivesUp(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) {
		return domain.Digest{}, errors.New("writer: 503")
	}
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	h.q.add(request("1", 2))
	h.w.drain(context.Background())

	if len(h.q.failed) != 2 {
		t.Fatalf("failures recorded %+v, want 2", h.q.failed)
	}
	first, last := h.q.failed[0], h.q.failed[1]
	if !first.retry || first.retryIn != 10*time.Minute || !strings.Contains(first.msg, "writer: 503") {
		t.Errorf("first failure %+v, want a retry in 10m", first)
	}
	if last.retry || !strings.Contains(last.msg, "writer: 503") {
		t.Errorf("second failure %+v, want final", last)
	}
	if len(h.q.finished) != 0 || len(h.buttons.calls) != 0 {
		t.Errorf("finished %+v buttons %+v after failures", h.q.finished, h.buttons.calls)
	}
}

func TestWorkerConfigurableAttemptsAndBackoff(t *testing.T) {
	h := newHarness(t, WorkerConfig{MaxAttempts: 3, Backoff: time.Minute})
	h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) { return domain.Digest{}, errors.New("x") }
	h.q.add(request("1", 2))
	h.w.drain(context.Background())
	if len(h.q.failed) != 1 || !h.q.failed[0].retry || h.q.failed[0].retryIn != time.Minute {
		t.Errorf("attempt 2 of 3: %+v, want a retry in 1m", h.q.failed)
	}
}

// An article stored by an earlier attempt that failed afterwards is the
// result: no second research, which would also collide with it.
func TestWorkerFinishesWithAStoredDeepDive(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.store(domain.Digest{ID: 77, Slug: "story-hn-2", URL: "https://digest.example/digests/story-hn-2",
		Kind: domain.DigestStory, StorySource: "hn", StoryExternalID: "2"})
	h.q.add(request("2", 2))
	h.w.drain(context.Background())
	if h.gen.calls.Load() != 0 {
		t.Error("researched a story whose deep dive is stored")
	}
	if len(h.q.finished) != 1 || h.q.finished[0] != (finishCall{"hn:2", 77}) {
		t.Errorf("finished %+v", h.q.finished)
	}
	if len(h.buttons.calls) != 1 || h.buttons.calls[0].msgID != 502 {
		t.Errorf("button edits %+v", h.buttons.calls)
	}
}

// A stored deep dive that never got its reply under the post (the run died
// between saving and announcing) is finished without announcing again, and
// the gap is logged: a second reply could duplicate one whose id was lost.
func TestWorkerStoredDeepDiveWithoutAnnouncement(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	var logs strings.Builder
	h.w.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.q.store(domain.Digest{ID: 77, Slug: "story-hn-2", URL: "https://digest.example/digests/story-hn-2",
		Kind: domain.DigestStory, StorySource: "hn", StoryExternalID: "2"})
	h.q.add(request("2", 2))
	h.w.drain(context.Background())
	if len(h.q.finished) != 1 || h.gen.calls.Load() != 0 {
		t.Errorf("finished %+v, generator ran %d times", h.q.finished, h.gen.calls.Load())
	}
	if !strings.Contains(logs.String(), "no announcement under the post") {
		t.Errorf("the missing announcement was not logged:\n%s", logs.String())
	}

	// Announced: nothing to report.
	h = newHarness(t, WorkerConfig{})
	logs.Reset()
	h.w.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.q.store(domain.Digest{ID: 78, Slug: "story-hn-2", StorySource: "hn", StoryExternalID: "2",
		Kind: domain.DigestStory, AnnounceMessageID: 900})
	h.q.add(request("2", 2))
	h.w.drain(context.Background())
	if strings.Contains(logs.String(), "no announcement under the post") {
		t.Error("an announced deep dive was reported as unannounced")
	}
}

// A run that failed after it stored the article (an error on its way out)
// finishes with that article.
func TestWorkerRunFailedAfterStoring(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.gen.fn = func(_ context.Context, s domain.Summary) (domain.Digest, error) {
		h.q.store(domain.Digest{ID: 55, Slug: "story-hn-1", StorySource: "hn", StoryExternalID: "1", Kind: domain.DigestStory})
		return domain.Digest{}, errors.New("announce: telegram 502")
	}
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 1 || h.q.finished[0].digestID != 55 || len(h.q.failed) != 0 {
		t.Errorf("finished %+v failed %+v, want done with the stored digest", h.q.finished, h.q.failed)
	}
}

func TestWorkerGeneratorReturnsUnstoredDigest(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) { return domain.Digest{Slug: "x"}, nil }
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 0 || len(h.q.failed) != 1 || !h.q.failed[0].retry {
		t.Errorf("finished %+v failed %+v, want a retryable failure", h.q.finished, h.q.failed)
	}
}

func TestWorkerStoryProblems(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.q.add(domain.ResearchRequest{Source: "hn", ExternalID: "404", Attempts: 1})
		h.w.drain(context.Background())
		if h.gen.calls.Load() != 0 || len(h.q.failed) != 1 || h.q.failed[0].retry || !strings.Contains(h.q.failed[0].msg, "gone") {
			t.Errorf("failed %+v, want a final failure with no research", h.q.failed)
		}
	})
	t.Run("database error", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.stories.err = errors.New("connection reset")
		h.rebuild(WorkerConfig{})
		h.q.add(request("1", 1))
		h.w.drain(context.Background())
		if h.gen.calls.Load() != 0 || len(h.q.failed) != 1 || !h.q.failed[0].retry {
			t.Errorf("failed %+v, want a retry", h.q.failed)
		}
	})
	t.Run("digest lookup error", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.q.digestErr = errors.New("connection reset")
		h.q.add(request("1", 1))
		h.w.drain(context.Background())
		if h.gen.calls.Load() != 0 || len(h.q.failed) != 1 || !h.q.failed[0].retry {
			t.Errorf("failed %+v, want a retry", h.q.failed)
		}
	})
}

// Claimed again after the lease of its last attempt ran out: that worker
// died on it, so it is given up — unless its article made it to the store.
func TestWorkerLeaseRanOutOnTheLastAttempt(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.add(request("1", 3))
	h.w.drain(context.Background())
	if h.gen.calls.Load() != 0 || len(h.q.failed) != 1 || h.q.failed[0].retry {
		t.Errorf("failed %+v, generator ran %d; want a final failure and no research", h.q.failed, h.gen.calls.Load())
	}

	h = newHarness(t, WorkerConfig{})
	h.q.store(domain.Digest{ID: 8, Slug: "story-hn-1", StorySource: "hn", StoryExternalID: "1", Kind: domain.DigestStory})
	h.q.add(request("1", 3))
	h.w.drain(context.Background())
	if len(h.q.finished) != 1 || len(h.q.failed) != 0 {
		t.Errorf("finished %+v failed %+v, want done with the stored article", h.q.finished, h.q.failed)
	}
}

func TestWorkerShutdownReleases(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	h.gen.fn = func(ctx context.Context, _ domain.Summary) (domain.Digest, error) {
		cancel()
		<-ctx.Done()
		return domain.Digest{}, ctx.Err()
	}
	h.q.add(request("1", 1))
	h.q.add(request("2", 1))
	h.w.drain(ctx)
	if len(h.q.released) != 1 || h.q.released[0] != "hn:1" {
		t.Errorf("released %+v, want hn:1", h.q.released)
	}
	if len(h.q.failed) != 0 || len(h.q.finished) != 0 {
		t.Errorf("failed %+v finished %+v on shutdown", h.q.failed, h.q.finished)
	}
	if h.gen.calls.Load() != 1 {
		t.Errorf("claimed on after shutdown: %d runs", h.gen.calls.Load())
	}
}

func TestWorkerJobTimeout(t *testing.T) {
	h := newHarness(t, WorkerConfig{JobTimeout: 30 * time.Millisecond})
	h.gen.fn = func(ctx context.Context, _ domain.Summary) (domain.Digest, error) {
		<-ctx.Done()
		return domain.Digest{}, ctx.Err()
	}
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if len(h.q.failed) != 1 || !h.q.failed[0].retry || !strings.Contains(h.q.failed[0].msg, "deadline") {
		t.Errorf("failed %+v, want a retryable timeout", h.q.failed)
	}
	if len(h.q.released) != 0 {
		t.Error("a timeout was taken for a shutdown")
	}
	if h.q.leases[0] != 30*time.Millisecond+leaseSlack {
		t.Errorf("lease %v", h.q.leases[0])
	}
}

// A done write that keeps failing stops the drain; the lease brings the
// request back and the stored article finishes it.
func TestWorkerDoneWriteFails(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.finishErr = errors.New("connection reset")
	h.q.add(request("1", 1))
	h.q.add(request("2", 1))
	h.w.drain(context.Background())
	if h.gen.calls.Load() != 1 {
		t.Errorf("drain went on after an unrecorded result: %d runs", h.gen.calls.Load())
	}
	if h.q.finishTries != finishTries {
		t.Errorf("done write tried %d times, want %d", h.q.finishTries, finishTries)
	}
	if want := []time.Duration{2 * time.Second, 4 * time.Second}; fmt.Sprint(h.sleeps) != fmt.Sprint(want) {
		t.Errorf("waits between tries %v, want %v", h.sleeps, want)
	}
	if len(h.buttons.calls) != 0 {
		t.Error("button turned into a link for a request not marked done")
	}
}

// One failed done write (a DB blip at the end of a finished research) is
// tried again, so the request does not sit "running" for the ~30 minutes
// until its lease runs out, and the post's button still becomes the link.
func TestWorkerDoneWriteRetried(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.finishErr = errors.New("connection reset")
	h.q.finishFails = 1
	h.q.add(request("1", 1))
	h.q.add(request("2", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 2 || h.q.finished[0] != (finishCall{"hn:1", 101}) {
		t.Errorf("finished %+v, want both done", h.q.finished)
	}
	if h.q.finishTries != 3 || len(h.sleeps) != 1 || h.sleeps[0] != 2*time.Second {
		t.Errorf("tries %d, waits %v; want one retry after 2s, then the second request's write", h.q.finishTries, h.sleeps)
	}
	if len(h.buttons.calls) != 2 || h.buttons.calls[0].msgID != 501 {
		t.Errorf("button edits %+v", h.buttons.calls)
	}
}

// A request that is gone cannot be marked done by trying again.
func TestWorkerDoneWriteNotFoundIsNotRetried(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.q.finishErr = fmt.Errorf("finish: %w", store.ErrNotFound)
	h.q.add(request("1", 1))
	h.w.drain(context.Background())
	if h.q.finishTries != 1 || len(h.sleeps) != 0 {
		t.Errorf("tries %d, waits %v; want a single try", h.q.finishTries, h.sleeps)
	}
}

func TestWorkerButtonFailureIsNotAFailure(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	h.buttons.err = errors.New("message to edit not found")
	h.q.add(request("1", 1))
	h.q.add(request("2", 1))
	h.w.drain(context.Background())
	if len(h.q.finished) != 2 || len(h.q.failed) != 0 {
		t.Errorf("finished %+v failed %+v, want both done", h.q.finished, h.q.failed)
	}
}

func TestWorkerFailureWrites(t *testing.T) {
	t.Run("taken over meanwhile: move on", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.q.failErr = fmt.Errorf("fail: %w", store.ErrResearchNotRunning)
		h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) { return domain.Digest{}, errors.New("x") }
		h.q.add(request("1", 1))
		h.q.add(request("2", 1))
		h.w.drain(context.Background())
		if h.gen.calls.Load() != 2 {
			t.Errorf("%d runs, want the drain to go on", h.gen.calls.Load())
		}
	})
	t.Run("not recorded: stop", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.q.failErr = errors.New("connection reset")
		h.gen.fn = func(context.Context, domain.Summary) (domain.Digest, error) { return domain.Digest{}, errors.New("x") }
		h.q.add(request("1", 1))
		h.q.add(request("2", 1))
		h.w.drain(context.Background())
		if h.gen.calls.Load() != 1 {
			t.Errorf("%d runs, want the drain to stop", h.gen.calls.Load())
		}
	})
	t.Run("claim error: stop", func(t *testing.T) {
		h := newHarness(t, WorkerConfig{})
		h.q.claimErr = errors.New("connection reset")
		h.w.drain(context.Background())
		if len(h.q.leases) != 1 || h.gen.calls.Load() != 0 {
			t.Errorf("%d claims, %d runs", len(h.q.leases), h.gen.calls.Load())
		}
	})
}

// One research at a time, oldest first, all in one drain.
func TestWorkerOneAtATime(t *testing.T) {
	h := newHarness(t, WorkerConfig{})
	for _, id := range []string{"1", "2", "3"} {
		h.q.add(request(id, 1))
	}
	h.gen.delay = 5 * time.Millisecond
	h.w.drain(context.Background())
	if strings.Join(h.gen.stories, ",") != "hn:1,hn:2,hn:3" || h.gen.maxAlive.Load() != 1 {
		t.Errorf("ran %v, at most %d at once", h.gen.stories, h.gen.maxAlive.Load())
	}
	if len(h.q.finished) != 3 {
		t.Errorf("finished %+v", h.q.finished)
	}
}

func TestWorkerRunWakesOnNotify(t *testing.T) {
	h := newHarness(t, WorkerConfig{PollInterval: time.Hour})
	done := make(chan struct{})
	h.gen.fn = func(ctx context.Context, s domain.Summary) (domain.Digest, error) {
		defer close(done)
		d := domain.Digest{ID: 1, Slug: "story-hn-1", StorySource: "hn", StoryExternalID: "1", Kind: domain.DigestStory}
		h.q.store(d)
		return d, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		h.w.Run(ctx)
	}()

	// Wake-ups never block and coalesce.
	for range 5 {
		h.w.Notify()
	}
	h.q.add(request("1", 1))
	h.w.Notify()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not pick the request up after Notify")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestWorkerDefaults(t *testing.T) {
	w := NewWorker(WorkerConfig{}, &fakeQueue{}, fakeStories{}, &fakeGenerator{}, nil, nil)
	if w.cfg.PollInterval != time.Minute || w.cfg.JobTimeout != 30*time.Minute || w.cfg.MaxAttempts != 2 ||
		w.cfg.Backoff != 10*time.Minute || w.logger == nil {
		t.Errorf("defaults %+v", w.cfg)
	}
}
