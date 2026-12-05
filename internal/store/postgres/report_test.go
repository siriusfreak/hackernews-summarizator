package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
)

func queueStory(t *testing.T, st *Store, id string, score, comments int) {
	t.Helper()
	if err := st.MarkProcessed(context.Background(), domain.Summary{
		StoryID: id, SourceName: "hackernews", Title: "Story " + id, Text: "TL;DR: " + id,
		ArticleURL: "https://www.example.com/" + id + "/?utm_source=hn",
		Score:      score, NumComments: comments, GeneratedAt: time.Now(), AwaitingReport: true,
	}); err != nil {
		t.Fatalf("MarkProcessed %s: %v", id, err)
	}
}

func TestReportQueue(t *testing.T) {
	st := openTestStore(t, testDB(t))
	ctx := context.Background()
	addStory(t, st, "hackernews", "posted", 900) // posted on its own: never in a report
	queueStory(t, st, "a", 10, 0)
	queueStory(t, st, "b", 10, 50)
	queueStory(t, st, "c", 300, 0)

	// Two replicas fire at once: exactly one gets the stories.
	var wg sync.WaitGroup
	got := make([][]domain.Summary, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := st.ClaimReport(ctx)
			if err != nil {
				t.Errorf("ClaimReport: %v", err)
			}
			got[i] = s
		}()
	}
	wg.Wait()
	claimed := append(got[0], got[1]...)
	if len(claimed) != 3 || (len(got[0]) != 0 && len(got[1]) != 0) {
		t.Fatalf("claims = %d + %d stories, want all three in one", len(got[0]), len(got[1]))
	}
	byID := map[string]domain.Summary{}
	for _, c := range claimed {
		byID[c.StoryID] = c
	}
	if byID["c"].Text != "TL;DR: c" || byID["b"].NumComments != 50 || byID["a"].Resurfaced {
		t.Errorf("claimed = %+v", claimed)
	}
	claimed = []domain.Summary{byID["c"], byID["b"], byID["a"]}

	// The post of the last one failed: it comes back, the others are posted.
	if err := st.RequeueReport(ctx, claimed[2:]); err != nil {
		t.Fatal(err)
	}
	claimed[0].ReportPos, claimed[1].ReportPos = 1, 2
	if err := st.SetReportPost(ctx, 555, claimed[:2]); err != nil {
		t.Fatal(err)
	}
	again, err := st.ClaimReport(ctx)
	if err != nil || len(again) != 1 || again[0].StoryID != "a" {
		t.Fatalf("second claim = %+v, %v; want story a", again, err)
	}

	// A deep dive of story b shows in the post's items.
	saveDigest(t, st, storyDigest("dive-b", "hackernews", "b"))
	items, err := st.ReportItems(ctx, 555)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.ReportItem{
		{Pos: 1, Source: "hackernews", ExternalID: "c"},
		{Pos: 2, Source: "hackernews", ExternalID: "b", DigestSlug: "dive-b"},
	}
	if len(items) != 2 || items[0] != want[0] || items[1] != want[1] {
		t.Errorf("items = %+v, want %+v", items, want)
	}
	if items, _ := st.ReportItems(ctx, 900); len(items) != 0 {
		t.Errorf("a story's own post reads as a report: %+v", items)
	}
	s, err := st.StoryByID(ctx, "hackernews", "b")
	if err != nil || s.TelegramMsgID != 555 {
		t.Errorf("story b post = %d, %v; want 555 (its deep dive replies there)", s.TelegramMsgID, err)
	}
}

func TestCrossSourceMerge(t *testing.T) {
	st := openTestStore(t, testDB(t))
	ctx := context.Background()
	queueStory(t, st, "1", 300, 100)

	src, id, ok, err := st.StoryByURL(ctx, "http://example.com/1?utm_medium=x")
	if err != nil || !ok || src != "hackernews" || id != "1" {
		t.Fatalf("StoryByURL = %s/%s %v %v", src, id, ok, err)
	}
	if _, _, ok, _ := st.StoryByURL(ctx, "https://example.com/2"); ok {
		t.Error("an unknown article was found")
	}

	// Lobsters picks it up while it still waits for its report: recorded,
	// not resurfaced (it is in the next report anyway).
	lob := domain.Discussion{Source: "lobsters", ExternalID: "abc", URL: "https://lobste.rs/s/abc", Score: 40, NumComments: 9}
	if res, err := st.AddDiscussion(ctx, src, id, lob); err != nil || res {
		t.Fatalf("AddDiscussion = %v, %v", res, err)
	}
	if done, _ := st.IsProcessed(ctx, "lobsters", "abc"); !done {
		t.Error("the merged post would be summarized again")
	}
	claimed, err := st.ClaimReport(ctx)
	if err != nil || len(claimed) != 1 || len(claimed[0].Discussions) != 1 || claimed[0].Discussions[0] != lob {
		t.Fatalf("claimed = %+v, %v", claimed, err)
	}
	claimed[0].ReportPos = 1
	if err := st.SetReportPost(ctx, 700, claimed); err != nil {
		t.Fatal(err)
	}

	// The same Lobsters post again changes nothing; Lemmy is a new place:
	// the story is listed again, marked.
	if res, _ := st.AddDiscussion(ctx, src, id, lob); res {
		t.Error("a post already recorded resurfaced the story")
	}
	if res, err := st.AddDiscussion(ctx, src, id, domain.Discussion{Source: "lemmy", ExternalID: "9"}); err != nil || !res {
		t.Fatalf("lemmy AddDiscussion = %v, %v; want resurfaced", res, err)
	}
	// So does a second HN post of the same link? No: HN is the story's own source.
	if res, _ := st.AddDiscussion(ctx, src, id, domain.Discussion{Source: "hackernews", ExternalID: "2"}); res {
		t.Error("a repost on the story's own source resurfaced it")
	}
	again, err := st.ClaimReport(ctx)
	if err != nil || len(again) != 1 || !again[0].Resurfaced || len(again[0].Discussions) != 3 {
		t.Fatalf("second claim = %+v, %v", again, err)
	}
	again[0].ReportPos = 4
	if err := st.SetReportPost(ctx, 800, again); err != nil {
		t.Fatal(err)
	}
	// Both posts keep it in their keyboards; its deep dive replies to the newer.
	for _, msg := range []int64{700, 800} {
		if items, _ := st.ReportItems(ctx, msg); len(items) != 1 {
			t.Errorf("post %d items = %+v", msg, items)
		}
	}
	if s, _ := st.StoryByID(ctx, src, id); s.TelegramMsgID != 800 {
		t.Errorf("post = %d, want 800", s.TelegramMsgID)
	}
}

func TestReportDigestStaysOutOfTheDailySchedule(t *testing.T) {
	st := openTestStore(t, testDB(t))
	ctx := context.Background()
	id := saveDigest(t, st, domain.Digest{Slug: "report-2026-11-29-1700", Kind: domain.DigestReport})
	if err := st.SetDigestAnnouncement(ctx, id, 900); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.LastDigestAt(ctx); err != nil || ok {
		t.Errorf("LastDigestAt sees the report: ok=%v err=%v; the 20:00 digest would skip", ok, err)
	}
	d, _, _, err := st.DigestBySlug(ctx, "report-2026-11-29-1700")
	if err != nil || d.Kind != domain.DigestReport || d.AnnounceMessageID != 900 {
		t.Errorf("DigestBySlug = %+v, %v", d, err)
	}
	if list, total, err := st.ListDigests(ctx, 10, 0); err != nil || total != 0 || len(list) != 0 {
		t.Errorf("the archive lists the report: %d, %v", total, err)
	}
	jobs, err := st.PodcastQueue(ctx, time.Now().Add(-time.Hour), time.Minute, 0)
	if err != nil || len(jobs) != 1 || jobs[0].Digest.ID != id {
		t.Errorf("podcast queue = %+v, %v; want the report's episode", jobs, err)
	}
}
