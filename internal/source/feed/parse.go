package feed

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

// Item is one entry of an RSS 2.0, RSS 1.0 (RDF) or Atom feed.
type Item struct {
	ID        string // guid / id, the link when the feed has none
	Title     string
	Link      string
	Published time.Time // zero when the feed gives no date
}

type xmlLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Text string `xml:",chardata"`
}

type xmlEntry struct {
	Title     string    `xml:"title"`
	Links     []xmlLink `xml:"link"`
	GUID      string    `xml:"guid"`
	ID        string    `xml:"id"`
	PubDate   string    `xml:"pubDate"`
	Published string    `xml:"published"`
	Updated   string    `xml:"updated"`
	Date      string    `xml:"date"` // dc:date
}

type xmlFeed struct {
	Channel struct {
		Items []xmlEntry `xml:"item"`
	} `xml:"channel"`
	Items   []xmlEntry `xml:"item"`  // RSS 1.0: items beside the channel
	Entries []xmlEntry `xml:"entry"` // Atom
}

// Parse reads any of the three formats, in any charset the XML declares.
func Parse(body []byte) ([]Item, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.CharsetReader = charset.NewReaderLabel
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	var f xmlFeed
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse feed: %w", err)
	}
	var raw []xmlEntry
	raw = append(raw, f.Channel.Items...)
	raw = append(raw, f.Items...)
	raw = append(raw, f.Entries...)
	out := make([]Item, 0, len(raw))
	for _, e := range raw {
		it := Item{Title: clean(e.Title), Link: link(e.Links)}
		it.ID = strings.TrimSpace(e.GUID)
		if it.ID == "" {
			it.ID = strings.TrimSpace(e.ID)
		}
		if it.ID == "" {
			it.ID = it.Link
		}
		for _, d := range []string{e.Published, e.PubDate, e.Date, e.Updated} {
			if t, ok := parseDate(d); ok {
				it.Published = t
				break
			}
		}
		if it.Link != "" && it.Title != "" {
			out = append(out, it)
		}
	}
	return out, nil
}

// link picks the article link: RSS's text, Atom's rel="alternate" (or the
// first link without a rel).
func link(links []xmlLink) string {
	var first string
	for _, l := range links {
		if t := strings.TrimSpace(l.Text); t != "" && l.Href == "" {
			return t
		}
		if l.Href == "" {
			continue
		}
		if l.Rel == "alternate" {
			return strings.TrimSpace(l.Href)
		}
		if l.Rel == "" && first == "" {
			first = strings.TrimSpace(l.Href)
		}
	}
	return first
}

func clean(s string) string { return strings.Join(strings.Fields(s), " ") }

var dateLayouts = []string{
	time.RFC3339, time.RFC3339Nano, time.RFC1123Z, time.RFC1123,
	"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "2 Jan 2006 15:04:05 -0700",
	"Mon, 02 Jan 2006 15:04 -0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02",
}

func parseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
