package orchestrator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

type fakeSource struct{ stories []domain.Story }

func (f fakeSource) Name() string { return "hn" }
func (f fakeSource) TopStories(context.Context, int) ([]domain.Story, error) {
	return f.stories, nil
}

type fakeFetcher struct{}

func (fakeFetcher) Fetch(context.Context, domain.Story) (domain.FetchedContent, error) {
	return domain.FetchedContent{ArticleText: "text"}, nil
}

type fakeSummarizer struct{}

func (fakeSummarizer) Summarize(_ context.Context, s domain.Story, _ domain.FetchedContent) (domain.Summary, error) {
	return domain.Summary{StoryID: s.ExternalID, SourceName: s.SourceName, Title: s.Title, Text: "summary"}, nil
}

// fakePublisher answers each story with the scripted id or error.
type fakePublisher struct {
	ids  map[string]int64
	errs map[string]error
}

func (f fakePublisher) Publish(_ context.Context, s domain.Summary) (int64, error) {
	if err := f.errs[s.StoryID]; err != nil {
		return 0, err
	}
	return f.ids[s.StoryID], nil
}

type fakeStore struct {
	marked []domain.Summary
}

func (f *fakeStore) IsProcessed(context.Context, string, string) (bool, error) { return false, nil }
func (f *fakeStore) MarkProcessed(_ context.Context, s domain.Summary) error {
	f.marked = append(f.marked, s)
	return nil
}
func (f *fakeStore) Close() error { return nil }

// The channel post's id travels with the story into the store: the deep dive
// replies to it and turns its button into a link.
func TestRunStoresThePostID(t *testing.T) {
	stories := []domain.Story{
		{SourceName: "hn", ExternalID: "1", Title: "One"},
		{SourceName: "hn", ExternalID: "2", Title: "Two"},
		{SourceName: "hn", ExternalID: "3", Title: "Three"},
	}
	pub := fakePublisher{
		ids:  map[string]int64{"1": 501, "2": 0},
		errs: map[string]error{"3": errors.New("telegram 502")},
	}
	st := &fakeStore{}
	o := New([]source.NewsSource{fakeSource{stories}}, fakeFetcher{}, fakeSummarizer{}, pub, st, 10,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	o.pause = 0

	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 1: stored with its post; 2: posted, but the id is unknown — still
	// marked, or the next run would post it again; 3: not posted, not marked.
	if len(st.marked) != 2 {
		t.Fatalf("marked %d stories, want 2: %+v", len(st.marked), st.marked)
	}
	if st.marked[0].StoryID != "1" || st.marked[0].TelegramMsgID != 501 {
		t.Errorf("first marked %+v, want story 1 with post 501", st.marked[0])
	}
	if st.marked[1].StoryID != "2" || st.marked[1].TelegramMsgID != 0 {
		t.Errorf("second marked %+v, want story 2 with no post id", st.marked[1])
	}
}

func TestRunPauseEndsOnShutdown(t *testing.T) {
	stories := []domain.Story{{SourceName: "hn", ExternalID: "1"}, {SourceName: "hn", ExternalID: "2"}}
	st := &fakeStore{}
	o := New([]source.NewsSource{fakeSource{stories}}, fakeFetcher{}, fakeSummarizer{},
		fakePublisher{ids: map[string]int64{"1": 1, "2": 2}}, st, 10, slog.New(slog.NewTextHandler(io.Discard, nil)))
	o.pause = time.Hour
	if o2 := New(nil, nil, nil, nil, nil, 0, nil); o2.pause != pauseBetweenPosts {
		t.Errorf("default pause %v, want %v", o2.pause, pauseBetweenPosts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- o.Run(ctx) }()
	time.Sleep(50 * time.Millisecond) // the first story is out; Run pauses
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept pausing after shutdown")
	}
	if len(st.marked) != 1 {
		t.Errorf("marked %d stories, want 1", len(st.marked))
	}
}

// With the feed report on, a new story is stored awaiting it and not posted.
func TestRunQueuesForReport(t *testing.T) {
	stories := []domain.Story{{SourceName: "hn", ExternalID: "1", Title: "One"}}
	pub := fakePublisher{errs: map[string]error{"1": errors.New("must not be posted")}}
	st := &fakeStore{}
	o := New([]source.NewsSource{fakeSource{stories}}, fakeFetcher{}, fakeSummarizer{}, pub, st, 10,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	o.QueueForReport()

	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.marked) != 1 || !st.marked[0].AwaitingReport || st.marked[0].TelegramMsgID != 0 {
		t.Fatalf("marked = %+v", st.marked)
	}
}

// mergingStore knows one article already: a post of it from another source
// becomes its discussion, not a second summary.
type mergingStore struct {
	fakeStore
	added []domain.Discussion
}

func (m *mergingStore) StoryByURL(_ context.Context, u string) (string, string, bool, error) {
	if u == "https://known.example/a" {
		return "hackernews", "1", true, nil
	}
	return "", "", false, nil
}
func (m *mergingStore) AddDiscussion(_ context.Context, src, id string, d domain.Discussion) (bool, error) {
	m.added = append(m.added, d)
	return true, nil
}

type countingFetcher struct{ stories []domain.Story }

func (c *countingFetcher) Fetch(_ context.Context, s domain.Story) (domain.FetchedContent, error) {
	c.stories = append(c.stories, s)
	return domain.FetchedContent{ArticleText: "text"}, nil
}

func TestRunMergesAndSkipsComments(t *testing.T) {
	stories := []domain.Story{
		{SourceName: "lobsters", ExternalID: "x", URL: "https://known.example/a", DiscussURL: "https://lobste.rs/s/x", Score: 40},
		{SourceName: "lobsters", ExternalID: "y", URL: "https://new.example/b", DiscussURL: "https://lobste.rs/s/y", SkipComments: true},
	}
	st := &mergingStore{}
	f := &countingFetcher{}
	o := New([]source.NewsSource{fakeSource{stories}}, f, fakeSummarizer{}, fakePublisher{}, st, 10,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	o.QueueForReport()
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(st.added) != 1 || st.added[0].Source != "lobsters" || st.added[0].URL != "https://lobste.rs/s/x" || st.added[0].Score != 40 {
		t.Errorf("added = %+v", st.added)
	}
	if len(st.marked) != 1 || st.marked[0].StoryID != "y" {
		t.Errorf("marked = %+v, want only the new article", st.marked)
	}
	if len(f.stories) != 1 || f.stories[0].DiscussURL != "" {
		t.Errorf("fetched = %+v; a SkipComments story must be fetched without its discussion", f.stories)
	}
}

type slowSource struct {
	fakeSource
	calls *int
}

func (s slowSource) Info() source.Info { return source.Info{Name: "slow", Interval: time.Hour} }
func (s slowSource) TopStories(context.Context, int) ([]domain.Story, error) {
	*s.calls++
	return nil, nil
}

func TestRunHonoursSourceInterval(t *testing.T) {
	calls := 0
	o := New([]source.NewsSource{slowSource{calls: &calls}}, fakeFetcher{}, fakeSummarizer{}, fakePublisher{}, &fakeStore{}, 10,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return now }
	for _, step := range []time.Duration{0, 10 * time.Minute, 55 * time.Minute} {
		now = now.Add(step)
		_ = o.Run(context.Background())
	}
	if calls != 2 {
		t.Errorf("polls = %d, want 2 (at 12:00 and 13:05)", calls)
	}
}
