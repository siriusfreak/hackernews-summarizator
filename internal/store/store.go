package store

import (
	"context"
	"errors"
	"time"

	"hackernews-summarizator/internal/domain"
)

type Store interface {
	IsProcessed(ctx context.Context, sourceName, externalID string) (bool, error)
	// MarkProcessed records a published story, with the channel post it went
	// out as (summary.TelegramMsgID, 0 = unknown).
	MarkProcessed(ctx context.Context, summary domain.Summary) error
	Close() error
}

// ErrNotFound is wrapped by lookups whose row does not exist, so callers
// outside the store tell "no such row" from a database failure without
// knowing the driver.
var ErrNotFound = errors.New("not found")

// ErrStoryDigestExists is wrapped by SaveDigest when the story already has
// its deep dive: a retry after a save whose answer was lost must not write a
// second article about the same story.
var ErrStoryDigestExists = errors.New("the story already has a deep dive")

// DigestStore is the extra surface the daily digest needs. Kept separate from
// Store so the orchestrator's dependency stays narrow.
type DigestStore interface {
	RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error)
	// SaveDigest records the digest and returns its id, which later steps
	// (the announcement id, the podcast) are keyed by. Kind "" is stored as
	// DigestDaily; a DigestStory needs StorySource and StoryExternalID, and
	// a story has at most one (ErrStoryDigestExists).
	SaveDigest(ctx context.Context, d domain.Digest) (int64, error)
	// SetDigestAnnouncement remembers which channel post announced the digest,
	// so the podcast can be posted as a reply to it.
	SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error
	SlugTaken(ctx context.Context, slug string) (bool, error)
	// LastDigestAt is when the newest DAILY digest was published: the
	// schedule's "already ran" check and the next window's start. A story's
	// deep dive published at 19:50 must not make the 20:00 run skip.
	LastDigestAt(ctx context.Context) (time.Time, bool, error)
}

// ErrNotClaimed is SavePodcast's answer when the row is no longer the
// caller's to write: another worker claimed the job after the caller's lease
// ran out, the episode is already published, or the caller never claimed it.
// Nothing was written; the state belongs to whoever holds the claim now.
var ErrNotClaimed = errors.New("podcast job is not claimed by this worker")

// PodcastStore is the podcast worker's queue and state. Separate from
// DigestStore because the worker never writes digests and the digest
// generator never touches podcasts.
//
// Two replicas overlap during every rolling update, so a job is only worked
// on under a claim: ClaimPodcast hands it to exactly one caller, and
// SavePodcast only writes for the current claim. Every time the queue
// compares is set on the database clock, never on a pod's.
type PodcastStore interface {
	// PodcastQueue returns digests that still need podcast work, daily
	// digests before deep dives, oldest first within each: published at or
	// after since, with no podcast row yet or one that is
	// pending/rendered and due (next_attempt_at has passed). A digest whose
	// announcement id is unknown only becomes eligible announceGrace after it
	// was published, so the worker never races the announcement it replies
	// to, yet a digest whose announcement failed still gets a podcast.
	// limit <= 0 means no limit. The result is a snapshot, not a claim.
	PodcastQueue(ctx context.Context, since time.Time, announceGrace time.Duration, limit int) ([]PodcastJob, error)
	// ClaimPodcast takes the job of digestID for lease, atomically. It
	// succeeds when the digest has no podcast row yet (one is created,
	// pending) or its row is pending/rendered and due; next_attempt_at then
	// moves lease ahead and a new claim token is issued (p.Claim). Of any
	// number of concurrent callers exactly one gets ok; the others get
	// ok=false and must leave the job alone. p is the row as claimed: the
	// state to work from, not the queue's snapshot.
	ClaimPodcast(ctx context.Context, digestID int64, lease time.Duration) (p domain.Podcast, ok bool, err error)
	// SavePodcast writes the state of a job claimed with p.Claim. retryIn is
	// how long until the worker may pick the row up again; 0 means now. It
	// returns ErrNotClaimed, writing nothing, when the row is published, or
	// when p.Claim is stale and p is not the published state: an episode that
	// went out is recorded whoever holds the claim, because it is in the
	// channel either way and the record is what stops another post.
	SavePodcast(ctx context.Context, p domain.Podcast, retryIn time.Duration) error
}

// PodcastJob is one queue entry. When Exists is false there is no podcast row
// yet and Podcast holds only DigestID and Status (pending).
type PodcastJob struct {
	Digest  domain.Digest
	Podcast domain.Podcast
	Exists  bool
}

// ErrResearchNotRunning is FailResearch's and ReleaseResearch's answer when
// the request is not running any more: another worker took it over after the
// caller's lease ran out, or finished it. Nothing was written.
var ErrResearchNotRunning = errors.New("research request is not running")

// ResearchStore holds the research requests: who asked for a deep dive into
// which story, under the daily caps, and the research worker's queue over
// them. Every time it compares is on the database clock.
type ResearchStore interface {
	// RequestResearch is idempotent per story and applies both caps
	// atomically: requests are serialized in the database, so two presses in
	// the same millisecond cannot both pass a cap of 1, even from two
	// replicas. A request already queued, running or done is reported as
	// ResearchExisting and costs nothing; so is a failed one younger than an
	// hour (the button is not a retry loop). An older failed request is
	// queued again and counts against the caps again; so is a done request
	// whose digest was deleted (nothing else could ever research the story
	// again). dailyLimit caps the requests created in any 24 h,
	// userDailyLimit those of requesterID (checked only when requesterID !=
	// 0: the site has no user), siteDailyLimit those made from the site (via
	// ResearchViaSite), which is ResearchLimited too; a limit <= 0 means no
	// cap. A story missing from processed_stories is ResearchUnknownStory.
	// The request is returned as it stands after the call, with DigestSlug
	// when done; for Limited, UserLimited and UnknownStory it is zero unless
	// the story had a request before.
	RequestResearch(ctx context.Context, source, externalID, via string, requesterID int64, dailyLimit, userDailyLimit, siteDailyLimit int) (domain.ResearchRequest, domain.ResearchOutcome, error)
	// ResearchFor returns the story's request, ok=false when there is none.
	ResearchFor(ctx context.Context, source, externalID string) (domain.ResearchRequest, bool, error)
	// ClaimResearch atomically takes the oldest queued request that is due
	// (or a running one whose lease expired: its worker died), sets it
	// running with a new lease and attempts+1. ok=false when nothing is due.
	ClaimResearch(ctx context.Context, lease time.Duration) (domain.ResearchRequest, bool, error)
	// FinishResearch marks the request done with the digest it produced.
	// Done wins over any state: the article exists either way.
	FinishResearch(ctx context.Context, source, externalID string, digestID int64) error
	// FailResearch records a failed attempt of a running request: retry=true
	// puts it back to queued, due after retryIn; false marks it failed. It
	// returns ErrResearchNotRunning, writing nothing, when the request is not
	// running.
	FailResearch(ctx context.Context, source, externalID, errMsg string, retry bool, retryIn time.Duration) error
	// ReleaseResearch hands a running request back unchanged, due now, and
	// takes back the attempt its claim counted: a shutdown in the middle of
	// the research is not the request's fault, and with two attempts it
	// would otherwise cost half the budget. ErrResearchNotRunning as above.
	ReleaseResearch(ctx context.Context, source, externalID string) error
}
