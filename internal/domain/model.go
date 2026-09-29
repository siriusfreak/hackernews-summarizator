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
	// AnnounceMessageID is the Telegram message id of the channel announcement
	// (0 if unknown). The podcast is posted as a reply to it, so the episode
	// sits under the post that links the article.
	AnnounceMessageID int64
}

// Podcast lifecycle. Rendering and posting are separate states so a failed
// Telegram upload retries the upload alone instead of paying for the LLM
// script and ten minutes of TTS again.
const (
	PodcastPending   = "pending"   // script/audio not produced yet
	PodcastRendered  = "rendered"  // MP3 on disk, not yet posted to Telegram
	PodcastPublished = "published" // posted
	PodcastFailed    = "failed"    // gave up after max attempts
)

// Podcast is the audio episode made from one digest (one row per digest).
type Podcast struct {
	DigestID      int64
	Status        string
	Attempts      int
	LastError     string
	FileName      string
	DurationSec   int
	SizeBytes     int64
	Script        string
	TelegramMsgID int64
	UpdatedAt     time.Time
	// Claim is the fencing token of the worker's claim on the job; every
	// claim issues a higher one, so a write carrying an older token comes
	// from a worker whose lease ran out and is refused.
	Claim int64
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
