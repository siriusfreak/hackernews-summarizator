package lobsters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTopStories(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
		 {"short_id":"xkvuyy","title":"Knuth: Moratorium","url":"https://knuth.example/m.html","score":63,"comment_count":17,
		  "comments_url":"https://lobste.rs/s/xkvuyy/knuth","created_at":"2026-11-28T15:55:08.846-06:00"},
		 {"short_id":"low","title":"Low","url":"https://x/low","score":3},
		 {"short_id":"text","title":"Ask","url":"","score":90}]`))
	}))
	defer srv.Close()
	s := New(25)
	s.url = srv.URL
	got, err := s.TopStories(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ExternalID != "xkvuyy" || got[0].NumComments != 17 || !got[0].SkipComments ||
		got[0].DiscussURL != "https://lobste.rs/s/xkvuyy/knuth" || got[0].PostedAt.IsZero() {
		t.Fatalf("got %+v", got)
	}
}
