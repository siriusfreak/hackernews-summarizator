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
		Score: score, NumComments: comments, GeneratedAt: time.Now(), AwaitingReport: true,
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
	if claimed[0].StoryID != "c" || claimed[1].StoryID != "b" || claimed[0].Text != "TL;DR: c" {
		t.Errorf("order = %s %s %s, want most discussed first", claimed[0].StoryID, claimed[1].StoryID, claimed[2].StoryID)
	}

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
