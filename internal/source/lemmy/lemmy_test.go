package lemmy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTopStories(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("community_name") != "selfhosted@lemmy.world" || r.URL.Query().Get("sort") != "TopDay" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"posts":[
		 {"post":{"id":1,"name":"Link","url":"https://blog.example/p","published":"2026-11-28T23:31:19Z"},"counts":{"score":215,"comments":88}},
		 {"post":{"id":2,"name":"Pic","url":"https://media.example/x.PNG?w=1"},"counts":{"score":500}},
		 {"post":{"id":3,"name":"Question","url":""},"counts":{"score":120,"comments":40}},
		 {"post":{"id":4,"name":"Low","url":"https://x"},"counts":{"score":5}}]}`))
	}))
	defer srv.Close()
	got, err := New(srv.URL, []Community{{Name: "selfhosted@lemmy.world", MinScore: 100}}).TopStories(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v, want the link and the text post", got)
	}
	if got[0].URL != "https://blog.example/p" || got[0].DiscussURL != srv.URL+"/post/1" || got[0].NumComments != 88 {
		t.Errorf("link post = %+v", got[0])
	}
	if got[1].URL != srv.URL+"/post/3" || got[1].DiscussURL != "" {
		t.Errorf("text post = %+v; its page is the article", got[1])
	}
}
