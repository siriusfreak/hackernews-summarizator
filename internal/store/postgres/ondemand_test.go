package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
)

// A link summarized on demand is stored so its reply's page and research
// button work; posted again it is overwritten (the newer reply is the one its
// deep dive answers), and the daily digest never reviews it.
func TestSaveOnDemand(t *testing.T) {
	st := openTestStore(t, testDB(t))
	ctx := context.Background()
	now := time.Now()
	s := domain.Summary{
		StoryID: "ondemand-0123456789abcdef", SourceName: domain.SourceOnDemand, Title: "github.com",
		ArticleURL: "https://github.com/Niko1221/Strata", Text: "TL;DR: первая версия", GeneratedAt: now,
	}

	// Saved before the reply (no post yet), then with the reply's id.
	if err := st.SaveOnDemand(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.TelegramMsgID = 701
	if err := st.SaveOnDemand(ctx, s); err != nil {
		t.Fatal(err)
	}
	got, err := st.StoryByID(ctx, domain.SourceOnDemand, s.StoryID)
	if err != nil || got.TelegramMsgID != 701 || got.Title != "github.com" || len(got.Tags) != 0 {
		t.Fatalf("stored %+v, %v", got, err)
	}

	// Posted again: the new summary replaces the old; the save before the
	// new reply keeps the old post id, the one after records the new.
	s.Title, s.Text, s.Tags, s.TelegramMsgID = "Niko1221/Strata — Qwen3.8", "TL;DR: вторая версия", []string{"#LLM"}, 0
	if err := st.SaveOnDemand(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.StoryByID(ctx, domain.SourceOnDemand, s.StoryID); got.TelegramMsgID != 701 || got.Text != "TL;DR: вторая версия" ||
		got.Title != "Niko1221/Strata — Qwen3.8" || !slices.Equal(got.Tags, []string{"#LLM"}) {
		t.Errorf("after the second summary: %+v", got)
	}
	s.TelegramMsgID = 802
	if err := st.SaveOnDemand(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.StoryByID(ctx, domain.SourceOnDemand, s.StoryID); got.TelegramMsgID != 802 {
		t.Errorf("post id %d, want 802", got.TelegramMsgID)
	}

	// A press of its research button finds the story.
	if _, outcome, err := st.RequestResearch(ctx, domain.SourceOnDemand, s.StoryID, domain.ResearchViaTelegram, 1, 10, 3, 4); err != nil ||
		outcome != domain.ResearchCreated {
		t.Errorf("research request: %v, %v", outcome, err)
	}

	// Feed stories only overwrite nothing, and only they reach the digest.
	feed := domain.Summary{StoryID: "1", SourceName: "hackernews", Title: "HN", Text: "x", GeneratedAt: now}
	if err := st.SaveOnDemand(ctx, feed); err == nil {
		t.Error("a feed story was saved as on-demand")
	}
	if err := st.MarkProcessed(ctx, feed); err != nil {
		t.Fatal(err)
	}
	recent, err := st.RecentSummaries(ctx, now.Add(-time.Hour), now.Add(time.Hour), 10)
	if err != nil || len(recent) != 1 || recent[0].SourceName != "hackernews" {
		t.Errorf("recent summaries %+v, %v", recent, err)
	}
}
