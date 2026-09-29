package store

import (
	"context"
	"errors"
	"time"

	"hackernews-summarizator/internal/domain"
)

type Store interface {
	IsProcessed(ctx context.Context, sourceName, externalID string) (bool, error)
	MarkProcessed(ctx context.Context, summary domain.Summary) error
	Close() error
}

// DigestStore is the extra surface the daily digest needs. Kept separate from
// Store so the orchestrator's dependency stays narrow.
type DigestStore interface {
	RecentSummaries(ctx context.Context, since, until time.Time, limit int) ([]domain.Summary, error)
	// SaveDigest records the digest and returns its id, which later steps
	// (the announcement id, the podcast) are keyed by.
	SaveDigest(ctx context.Context, d domain.Digest) (int64, error)
	// SetDigestAnnouncement remembers which channel post announced the digest,
	// so the podcast can be posted as a reply to it.
	SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error
	SlugTaken(ctx context.Context, slug string) (bool, error)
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
	// PodcastQueue returns digests that still need podcast work, oldest first:
	// published at or after since, with no podcast row yet or one that is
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
