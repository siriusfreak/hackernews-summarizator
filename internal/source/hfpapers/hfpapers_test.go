package hfpapers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTopStories(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[
		 {"paper":{"id":"2611.33885","title":"LayoutRecall","upvotes":66},"numComments":2,"publishedAt":"2026-11-24T19:00:00.000Z"},
		 {"paper":{"id":"2611.1","title":"Meh","upvotes":4}}]`))
	}))
	defer srv.Close()
	s := New(30)
	s.url = srv.URL
	got, err := s.TopStories(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].URL != "https://arxiv.org/abs/2611.33885" || got[0].DiscussURL != "https://huggingface.co/papers/2611.33885" ||
		got[0].Score != 66 || !got[0].SkipComments {
		t.Fatalf("got %+v", got)
	}
}
