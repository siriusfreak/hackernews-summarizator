package feed

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveFeeds polls every built-in feed (FEEDS_LIVE=1): each must answer
// and parse; it prints what a poll would take.
func TestLiveFeeds(t *testing.T) {
	if os.Getenv("FEEDS_LIVE") == "" {
		t.Skip("FEEDS_LIVE=1 polls every feed on the internet")
	}
	srcs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range srcs {
		t.Run(s.Name(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			body, err := s.fetch(ctx, s.cfg.URL)
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			items, err := Parse(body)
			if err != nil || len(items) == 0 {
				t.Fatalf("parse: %d items, %v", len(items), err)
			}
			s.maxAge = 60 * 24 * time.Hour // see what the patterns pass over two months
			s.cfg.MaxPerPoll = 5
			s.fetch = func(context.Context, string) ([]byte, error) { return body, nil }
			got, _ := s.TopStories(ctx, 0)
			var dated int
			for _, it := range items {
				if !it.Published.IsZero() {
					dated++
				}
			}
			t.Logf("%s: %d items (%d dated, newest %s); a 60-day poll takes %d:", s.Name(), len(items), dated, items[0].Published.Format("2006-01-02"), len(got))
			for _, g := range got {
				t.Logf("   %s  %s", g.PostedAt.Format("2006-01-02"), g.Title)
			}
		})
	}
}
