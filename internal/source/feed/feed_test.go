package feed

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"
	"time"
)

const rss = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Blog</title>
<item><title>New &amp; shiny</title><link>https://ex.com/new</link><guid>g-new</guid><pubDate>Sat, 28 Nov 2026 10:00:00 +0000</pubDate></item>
<item><title>Old</title><link>https://ex.com/old</link><guid>g-old</guid><pubDate>Mon, 02 Nov 2026 10:00:00 +0000</pubDate></item>
<item><title>[$] Paywalled</title><link>https://ex.com/pay</link><pubDate>Sat, 28 Nov 2026 09:00:00 GMT</pubDate></item>
</channel></rss>`

const atom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><title>R</title>
<entry><id>tag:github.com,2008:Repository/1/v1.10.0</id><title>v1.10.0</title>
<link rel="alternate" type="text/html" href="https://github.com/o/r/releases/tag/v1.10.0"/><updated>2026-11-27T10:00:00Z</updated></entry>
<entry><id>tag:x/v1.10.1</id><title>v1.10.1</title><link rel="alternate" href="https://github.com/o/r/releases/tag/v1.10.1"/><updated>2026-11-28T10:00:00Z</updated></entry>
<entry><id>tag:x/v1.11.0-rc.0</id><title>v1.11.0-rc.0</title><link rel="alternate" href="https://github.com/o/r/releases/tag/v1.11.0-rc.0"/><updated>2026-11-28T11:00:00Z</updated></entry>
</feed>`

const rdfKOI8 = "<?xml version=\"1.0\" encoding=\"koi8-r\"?>\n<rdf:RDF xmlns:rdf=\"http://www.w3.org/1999/02/22-rdf-syntax-ns#\" xmlns=\"http://purl.org/rss/1.0/\" xmlns:dc=\"http://purl.org/dc/elements/1.1/\">" +
	"<channel><title>x</title></channel><item><title>\xf0\xd2\xc9\xd7\xc5\xd4</title><link>https://ex.ru/1</link><dc:date>2026-11-28T10:00:00+03:00</dc:date></item></rdf:RDF>"

func src(t *testing.T, c Config, body string) *Source {
	t.Helper()
	s, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC) }
	s.fetch = func(context.Context, string) ([]byte, error) { return []byte(body), nil }
	return s
}

func TestRSSTakesNewItemsThatPass(t *testing.T) {
	s := src(t, Config{Name: "lwn", URL: "u", Section: "blogs", Exclude: `\[\$\]`}, rss)
	got, err := s.TopStories(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Title != "New & shiny" || got[0].URL != "https://ex.com/new" || got[0].ExternalID != ItemID("g-new") {
		t.Fatalf("got %+v; want only the new, unpaywalled item", got)
	}
	if got[0].SourceName != "lwn" || got[0].DiscussURL != "" {
		t.Errorf("story = %+v", got[0])
	}
}

func TestAtomReleasesFilter(t *testing.T) {
	s := src(t, Config{Name: "rel-x", URL: "u", Section: "releases", Include: `^v?\d+\.\d+\.0$`}, atom)
	got, _ := s.TopStories(context.Background(), 0)
	if len(got) != 1 || got[0].Title != "v1.10.0" || got[0].URL != "https://github.com/o/r/releases/tag/v1.10.0" {
		t.Fatalf("got %+v; want the minor release only", got)
	}
}

func TestRDFInKOI8(t *testing.T) {
	items, err := Parse([]byte(rdfKOI8))
	if err != nil || len(items) != 1 || items[0].Title != "Привет" || items[0].Published.IsZero() {
		t.Fatalf("items = %+v, %v", items, err)
	}
}

func TestMaxPerPollNewestFirst(t *testing.T) {
	s := src(t, Config{Name: "b", URL: "u", Section: "blogs", MaxPerPoll: 1, MaxAge: "720h"}, rss)
	got, _ := s.TopStories(context.Background(), 0)
	if len(got) != 1 || got[0].Title != "New & shiny" {
		t.Fatalf("got %+v", got)
	}
}

func TestBuiltInListIsValid(t *testing.T) {
	srcs, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) < 50 {
		t.Errorf("only %d feeds", len(srcs))
	}
	// Every name fits the research button with the longest id.
	for _, s := range srcs {
		if n := len("rs:" + s.Name() + ":" + ItemID("x")); n > 64 {
			t.Errorf("%s: callback data of %d bytes", s.Name(), n)
		}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	for _, c := range []Config{
		{Name: "Bad:Name", URL: "u", Section: "blogs"},
		{Name: "x", Section: "blogs"},
		{Name: "x", URL: "u", Section: "nope"},
		{Name: "x", URL: "u", Section: "blogs", Include: "("},
		{Name: "x", URL: "u", Section: "blogs", Interval: "soon"},
	} {
		if _, err := New(c); err == nil {
			b, _ := json.Marshal(c)
			t.Errorf("New(%s) accepted", b)
		}
	}
	_ = regexp.MustCompile
}
