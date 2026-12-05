package research

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/store/postgres"
)

// pgStore opens a migrated store on a throwaway database of the server
// PODCAST_PG_URL points at; the database named in the URL is not touched.
//
//	docker run -d --rm --name research-pg-test -e POSTGRES_PASSWORD=postgres -p 55441:5432 postgres:16-alpine
//	PODCAST_PG_URL=postgres://postgres:postgres@localhost:55441/postgres?sslmode=disable go test ./internal/research/
func pgStore(t *testing.T) *postgres.Store {
	t.Helper()
	base := os.Getenv("PODCAST_PG_URL")
	if base == "" {
		t.Skip("PODCAST_PG_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("research_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	st, err := postgres.NewStore(ctx, u.String())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	return st
}

// storingGenerator stands in for digest.Generator.RunStory: it stores a deep
// dive the way the real one does (kind story, the story's slug), without the
// models.
type storingGenerator struct{ st *postgres.Store }

func (g storingGenerator) RunStory(ctx context.Context, s domain.Summary) (domain.Digest, error) {
	d := domain.Digest{
		Slug: "story-" + s.SourceName + "-" + s.StoryID, Title: "Разбор: " + s.Title, Article: "Текст разбора.",
		URL:  "https://digest.example/digests/story-" + s.SourceName + "-" + s.StoryID,
		Kind: domain.DigestStory, StorySource: s.SourceName, StoryExternalID: s.StoryID,
		PeriodStart: s.GeneratedAt, PeriodEnd: time.Now(),
	}
	id, err := g.st.SaveDigest(ctx, d)
	if err != nil {
		return domain.Digest{}, err
	}
	d.ID = id
	return d, nil
}

// TestResearchFlowOnPG runs a press through the real store: the request, the
// worker, the stored deep dive, the button, and the podcast queue after it.
func TestResearchFlowOnPG(t *testing.T) {
	ctx := context.Background()
	st := pgStore(t)
	for _, s := range []domain.Summary{
		{SourceName: "hn", StoryID: "1", Title: "Posted", ArticleURL: "https://a/1", DiscussURL: "https://hn/1", Text: "s", TelegramMsgID: 501},
		{SourceName: "hn", StoryID: "2", Title: "Site only", ArticleURL: "https://a/2", DiscussURL: "https://hn/2", Text: "s"},
	} {
		s.GeneratedAt = time.Now()
		if err := st.MarkProcessed(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	buttons := &fakeButtons{}
	w := NewWorker(WorkerConfig{SiteBaseURL: "https://digest.example"}, st, st, storingGenerator{st}, buttons, quietLogger())
	svc := NewService(ServiceConfig{Enabled: true}, st, w.Notify, quietLogger())

	if _, o, err := svc.Request(ctx, "hn", "1", domain.ResearchViaTelegram, 7); err != nil || o != domain.ResearchCreated {
		t.Fatalf("press under the post: %v %v", o, err)
	}
	if _, o, err := svc.Request(ctx, "hn", "2", domain.ResearchViaSite, 0); err != nil || o != domain.ResearchCreated {
		t.Fatalf("press on the site: %v %v", o, err)
	}
	if r, o, err := svc.Request(ctx, "hn", "1", domain.ResearchViaSite, 0); err != nil || o != domain.ResearchExisting || r.Status != domain.ResearchQueued {
		t.Fatalf("second press: %+v %v %v", r, o, err)
	}
	if _, o, _ := svc.Request(ctx, "hn", "404", domain.ResearchViaSite, 0); o != domain.ResearchUnknownStory {
		t.Fatalf("unknown story: %v", o)
	}

	w.drain(ctx)

	for id, slug := range map[string]string{"1": "story-hn-1", "2": "story-hn-2"} {
		r, ok, err := svc.Status(ctx, "hn", id)
		if err != nil || !ok || r.Status != domain.ResearchDone || r.DigestSlug != slug || r.Attempts != 1 {
			t.Errorf("status of %s: %+v ok=%v err=%v", id, r, ok, err)
		}
	}
	if len(buttons.calls) != 1 || buttons.calls[0] != (buttonCall{501, ButtonText, "https://digest.example/digests/story-hn-1"}) {
		t.Errorf("button edits %+v, want only the posted story's", buttons.calls)
	}
	if r, o, _ := svc.Request(ctx, "hn", "1", domain.ResearchViaTelegram, 8); o != domain.ResearchExisting || r.DigestSlug != "story-hn-1" {
		t.Errorf("press after it is done: %+v %v", r, o)
	}

	// The deep dives go to the podcast: the site-only one at once, the one
	// under a post once its announcement is in (or the grace has passed).
	jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), 15*time.Minute, 0)
	if err != nil || len(jobs) != 1 || jobs[0].Digest.Slug != "story-hn-2" || !jobs[0].Digest.IsStory() {
		t.Errorf("podcast queue: %+v err %v; want the site-only deep dive", jobs, err)
	}
	if jobs, _ := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), 0, 0); len(jobs) != 2 {
		t.Errorf("podcast queue without the grace: %d jobs, want 2", len(jobs))
	}
	// And they are not daily digests.
	if _, ok, err := st.LastDigestAt(ctx); err != nil || ok {
		t.Errorf("LastDigestAt with only deep dives: ok=%v err=%v", ok, err)
	}
	if list, total, err := st.ListDigests(ctx, 10, 0); err != nil || total != 0 || len(list) != 0 {
		t.Errorf("archive: %d items, total %d, err %v", len(list), total, err)
	}
}

// TestServiceCapsOnPG: 20 presses on 20 stories at once with a daily limit
// of 5 create exactly 5 requests and wake the worker 5 times.
func TestServiceCapsOnPG(t *testing.T) {
	ctx := context.Background()
	st := pgStore(t)
	const n = 20
	for i := range n {
		if err := st.MarkProcessed(ctx, domain.Summary{SourceName: "hn", StoryID: fmt.Sprint(i), Title: "T",
			ArticleURL: "a", DiscussURL: "d", Text: "s", GeneratedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	var notified atomic.Int32
	svc := NewService(ServiceConfig{Enabled: true, DailyLimit: 5, UserDailyLimit: 3}, st, func() { notified.Add(1) }, quietLogger())

	var mu sync.Mutex
	var wg sync.WaitGroup
	outcomes := map[domain.ResearchOutcome]int{}
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, o, err := svc.Request(ctx, "hn", fmt.Sprint(i), domain.ResearchViaTelegram, int64(100+i))
			if err != nil {
				t.Errorf("Request: %v", err)
				return
			}
			mu.Lock()
			outcomes[o]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if outcomes[domain.ResearchCreated] != 5 || outcomes[domain.ResearchLimited] != n-5 || notified.Load() != 5 {
		t.Errorf("outcomes %v, notified %d; want 5 created, %d limited, 5 wake-ups", outcomes, n-5, notified.Load())
	}
}
