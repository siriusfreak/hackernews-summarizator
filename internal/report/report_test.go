package report

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
)

type fakeStore struct {
	queue    []domain.Summary
	posted   map[int64][]domain.Summary
	requeued []domain.Summary
}

func (f *fakeStore) ClaimReport(context.Context) ([]domain.Summary, error) {
	q := f.queue
	f.queue = nil
	return q, nil
}
func (f *fakeStore) RequeueReport(_ context.Context, s []domain.Summary) error {
	f.requeued = append(f.requeued, s...)
	return nil
}
func (f *fakeStore) SetReportPost(_ context.Context, id int64, s []domain.Summary) error {
	if f.posted == nil {
		f.posted = map[int64][]domain.Summary{}
	}
	f.posted[id] = s
	return nil
}

// fakePub posts the stories two per post and fails from post failAt on.
type fakePub struct {
	failAt int
	header string
	calls  int
}

func (f *fakePub) PublishReport(_ context.Context, header string, s []domain.Summary) ([]telegram.ReportPost, error) {
	f.calls++
	f.header = header
	var posts []telegram.ReportPost
	for i := 0; i < len(s); i += 2 {
		if f.failAt > 0 && len(posts)+1 >= f.failAt {
			return posts, errors.New("telegram 502")
		}
		posts = append(posts, telegram.ReportPost{MessageID: int64(10 + i), Stories: s[i:min(i+2, len(s))]})
	}
	return posts, nil
}

func stories(ids ...string) []domain.Summary {
	var out []domain.Summary
	for _, id := range ids {
		out = append(out, domain.Summary{SourceName: "hackernews", StoryID: id})
	}
	return out
}

var berlin, _ = time.LoadLocation("Europe/Berlin")

var testNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func newReporter(st Store, pub Publisher) *Reporter {
	return New(st, pub, berlin, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRunPostsAndRecords(t *testing.T) {
	st := &fakeStore{queue: stories("1", "2", "3")}
	pub := &fakePub{}
	if err := newReporter(st, pub).Run(context.Background(), time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if len(st.posted) != 2 || len(st.requeued) != 0 {
		t.Errorf("posted = %v, requeued = %v", st.posted, st.requeued)
	}
	if want := "<b>Что почитать · 29 ноября, 13:00</b>\n3 новые истории"; pub.header != want {
		t.Errorf("header = %q, want %q", pub.header, want)
	}
}

func TestRunNothingQueuedPostsNothing(t *testing.T) {
	pub := &fakePub{}
	if err := newReporter(&fakeStore{}, pub).Run(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if pub.calls != 0 {
		t.Error("an empty report was posted")
	}
}

func TestRunRequeuesWhatWasNotPosted(t *testing.T) {
	st := &fakeStore{queue: stories("1", "2", "3", "4", "5")}
	err := newReporter(st, &fakePub{failAt: 2}).Run(context.Background(), time.Now())
	if err == nil {
		t.Fatal("want the publish error")
	}
	if len(st.posted) != 1 {
		t.Errorf("recorded posts = %d, want 1", len(st.posted))
	}
	if len(st.requeued) != 3 || st.requeued[0].StoryID != "3" {
		t.Errorf("requeued = %+v, want stories 3-5", st.requeued)
	}
}
