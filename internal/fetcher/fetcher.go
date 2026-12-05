package fetcher

import (
	"context"
	"hackernews-summarizator/internal/domain"
)

type ContentFetcher interface {
	Fetch(ctx context.Context, story domain.Story) (domain.FetchedContent, error)
}
