package ghtrending

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestParseLivePage(t *testing.T) {
	body, err := os.ReadFile("testdata/go-3.html")
	if err != nil {
		t.Fatal(err)
	}
	repos, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 3 {
		t.Fatalf("repos = %d, want 3", len(repos))
	}
	r := repos[0]
	if r.FullName != "datazip-inc/olake-go" || r.Language != "Go" || r.Stars <= 0 || r.StarsToday <= 0 {
		t.Errorf("first repo = %+v", r)
	}
	for _, r := range repos {
		if r.StarsToday == 0 || !strings.Contains(r.FullName, "/") {
			t.Errorf("incomplete row %+v", r)
		}
	}
}

func TestParseChangedMarkupIsAnError(t *testing.T) {
	if _, err := Parse([]byte("<html><body>nothing here</body></html>")); err == nil {
		t.Fatal("a page with no rows must be an error, not an empty day")
	}
}

func TestTopStoriesDedupesAndFilters(t *testing.T) {
	body, _ := os.ReadFile("testdata/go-3.html")
	repos, _ := Parse(body)
	s := New([]Page{{"", 0}, {"go", 0}, {"rust", 0}})
	var urls []string
	s.fetch = func(_ context.Context, u string) ([]byte, error) {
		urls = append(urls, u)
		if strings.Contains(u, "rust") {
			return nil, errors.New("503")
		}
		return body, nil
	}
	got, err := s.TopStories(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(repos) {
		t.Errorf("stories = %d, want %d (the same repos on two pages count once)", len(got), len(repos))
	}
	if urls[0] != baseURL+"?since=daily" || urls[1] != baseURL+"/go?since=daily" {
		t.Errorf("urls = %v", urls)
	}
	st := got[0]
	if st.URL != "https://github.com/"+repos[0].FullName || !strings.HasPrefix(st.Title, repos[0].FullName) || st.Score != repos[0].StarsToday || len(st.ExternalID) != 12 {
		t.Errorf("story = %+v", st)
	}
	s.pages = []Page{{"", 1 << 30}}
	if got, _ := s.TopStories(context.Background(), 0); len(got) != 0 {
		t.Errorf("threshold ignored: %d", len(got))
	}
}

func TestParsePages(t *testing.T) {
	got, err := ParsePages("all:300, go:30,,Rust:40")
	if err != nil || len(got) != 3 || got[0] != (Page{"", 300}) || got[2] != (Page{"rust", 40}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"go", "go:x", ":5", "go:-1"} {
		if _, err := ParsePages(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
