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
	SaveDigest(ctx context.Context, d domain.Digest) error
	SlugTaken(ctx context.Context, slug string) (bool, error)
	LastDigestAt(ctx context.Context) (time.Time, bool, error)
}
