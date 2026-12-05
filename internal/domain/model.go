package domain

import (
	"strconv"
	"time"
)

type Story struct {
	SourceName  string
	ExternalID  string
	Title       string
	URL         string
	DiscussURL  string
	Score       int
	NumComments int
	PostedAt    time.Time
	// SkipComments keeps the discussion page out of the fetch: the source
	// asks not to be scraped (Lobsters), or has no comments worth reading.
	// DiscussURL is still linked.
	SkipComments bool
}

// Discussion is one more place a stored story is discussed: the same
// article posted to another source. The story itself is the first.
type Discussion struct {
	Source, ExternalID string
	URL                string
	Score, NumComments int
}

// SourceOnDemand is the source of the stories the bot summarizes from links
// posted in the chat: their ids are "ondemand-<hash of the URL>", and they
// have no score, no comments and no discussion.
const SourceOnDemand = "ondemand"

type FetchedContent struct {
	ArticleText string
	Comments    string
	// Title is the page's own headline when the fetch learned it, "" when
	// not. Only the bot uses it: a link posted in the chat comes with no
	// headline but its host.
	Title string
	// Repo is "owner/name" when ArticleText is a GitHub repository's
	// dossier rather than a page, so the summarizer reviews the repository.
	Repo string
}

type RelatedLink struct {
	Title string
	URL   string
}

// Digest kinds. A deep dive into one story is stored as a digest too, so the
// podcast worker turns it into an episode with no second audio pipeline; the
// kind keeps it out of what only the daily digests mean: the archive, the
// schedule's "already ran" check, the prev/next links.
const (
	DigestDaily = "daily"
	DigestStory = "story"
	// DigestReport is the podcast material of a feed report: the report's
	// best stories by section. Like a deep dive it stays out of the archive
	// and the schedule; its episode replies to the report's first post.
	DigestReport = "report"
)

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
	// Kind is DigestDaily (also meant when empty) or DigestStory.
	Kind string
	// StorySource and StoryExternalID name the story a DigestStory is about;
	// empty for a daily digest.
	StorySource     string
	StoryExternalID string
}

// IsStory reports whether d is a deep dive into one story rather than a
// daily digest.
func (d Digest) IsStory() bool { return d.Kind == DigestStory }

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
	// TelegramMsgID is the channel post of the feed item; 0 when unknown
	// (posted before the id was recorded). The story's deep dive is announced
	// as a reply to it, and its research button becomes a link to the result.
	TelegramMsgID int64
	// AwaitingReport marks a feed story stored without a post of its own: the
	// next feed report lists it (REPORT_AT) and then records its post.
	AwaitingReport bool
	// ReportPos is the story's number in the feed report it went out in (1,
	// 2, ...); 0 for a story posted on its own.
	ReportPos int
	// Discussions are the other sources that posted the same article
	// (matched by canon.URL), for the report's links and ranking.
	Discussions []Discussion
	// Resurfaced is a story already listed in an earlier report, listed again
	// because another source picked it up.
	Resurfaced bool
	// Section is the report section the story is listed under, and Places
	// how many sources brought it (both set by the reporter; 🔥 from 2).
	Section string
	Places  int
	// Related are other stories of the same report about the same event
	// (another outlet's article, the vendor's own post), listed under this
	// one (set by the reporter).
	Related []Summary
}

// ReportItem is one numbered story of a feed report post, with its deep
// dive's slug once there is one: the post's keyboard is rebuilt from these.
type ReportItem struct {
	Pos                int
	Source, ExternalID string
	DigestSlug         string
}

// Research request lifecycle: queued -> running -> done; a failed attempt
// goes back to queued, and failed is where it ends once the attempts are
// used up.
const (
	ResearchQueued  = "queued"
	ResearchRunning = "running"
	ResearchDone    = "done"
	ResearchFailed  = "failed"
)

// Where a research request came from (ResearchRequest.RequestedVia).
const (
	ResearchViaTelegram = "telegram"
	ResearchViaSite     = "site"
)

// ResearchRequest is a request for a deep dive into one story. There is at
// most one per story, however many people press the button.
type ResearchRequest struct {
	Source, ExternalID string
	Status             string
	RequestedVia       string // "telegram" | "site"
	RequesterID        int64  // Telegram user id; 0 for the site
	Attempts           int
	LastError          string
	DigestID           int64  // set when done
	DigestSlug         string // joined from digests for the API; "" until done
	RequestedAt        time.Time
	UpdatedAt          time.Time
}

// ResearchOutcome says what a request for research did.
type ResearchOutcome int

const (
	ResearchCreated      ResearchOutcome = iota // new request queued (or a failed one re-queued)
	ResearchExisting                            // already queued/running/done, or failed < 1 h ago (Status says which): nothing new
	ResearchLimited                             // global daily cap reached
	ResearchUserLimited                         // this Telegram user's daily cap reached
	ResearchUnknownStory                        // no such story in processed_stories
	ResearchDisabled                            // feature off
)

// String names the outcome for logs.
func (o ResearchOutcome) String() string {
	switch o {
	case ResearchCreated:
		return "created"
	case ResearchExisting:
		return "existing"
	case ResearchLimited:
		return "limited"
	case ResearchUserLimited:
		return "user_limited"
	case ResearchUnknownStory:
		return "unknown_story"
	case ResearchDisabled:
		return "disabled"
	}
	return "ResearchOutcome(" + strconv.Itoa(int(o)) + ")"
}
