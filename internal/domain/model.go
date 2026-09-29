package domain

import "time"

type Story struct {
	SourceName  string
	ExternalID  string
	Title       string
	URL         string
	DiscussURL  string
	Score       int
	NumComments int
	PostedAt    time.Time
}

type FetchedContent struct {
	ArticleText string
	Comments    string
}

type RelatedLink struct {
	Title string
	URL   string
}

// Digest is one published review. The article text is stored rather than the
// rendered page: the site renders it, and the Telegram post only links to it.
type Digest struct {
	ID          int64
	Slug        string
	Title       string
	Article     string
	URL         string
	Sources     []RelatedLink
	PeriodStart time.Time
	PeriodEnd   time.Time
	PublishedAt time.Time
}

// DigestRef is a neighbour link in the archive (previous / next digest).
type DigestRef struct {
	Slug  string
	Title string
}

// TagCount is one entry of the tag cloud.
type TagCount struct {
	Tag   string
	Count int
}

// StoryFilter narrows the site's story feed.
type StoryFilter struct {
	Tag    string
	Query  string
	Limit  int
	Offset int
}

type Summary struct {
	StoryID      string
	SourceName   string
	Title        string
	ArticleURL   string
	DiscussURL   string
	Text         string
	Tags         []string
	RelatedLinks []RelatedLink
	// Score and NumComments are carried over from the source story so the daily
	// digest can rank by how discussed a story was.
	Score       int
	NumComments int
	GeneratedAt time.Time
}
