package store

import (
	"context"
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

// PodcastStore is the podcast worker's queue and state. Separate from
// DigestStore because the worker never writes digests and the digest
// generator never touches podcasts.
type PodcastStore interface {
	// PodcastQueue returns digests that still need podcast work, oldest first:
	// published at or after since, with no podcast row yet or one that is
	// pending/rendered and due (next_attempt_at has passed). A digest whose
	// announcement id is unknown only becomes eligible announceGrace after it
	// was published, so the worker never races the announcement it replies
	// to, yet a digest whose announcement failed still gets a podcast.
	// limit <= 0 means no limit.
	PodcastQueue(ctx context.Context, since time.Time, announceGrace time.Duration, limit int) ([]PodcastJob, error)
	// SavePodcast upserts the podcast row of p.DigestID. nextAttemptAt is
	// when the worker may pick the row up again; the zero time means now.
	SavePodcast(ctx context.Context, p domain.Podcast, nextAttemptAt time.Time) error
}

// PodcastJob is one queue entry. When Exists is false there is no podcast row
// yet and Podcast holds only DigestID and Status (pending).
type PodcastJob struct {
	Digest  domain.Digest
	Podcast domain.Podcast
	Exists  bool
}
