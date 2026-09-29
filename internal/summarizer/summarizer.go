package summarizer

import (
	"context"
	"hackernews-summarizator/internal/domain"
)

type Summarizer interface {
	Summarize(ctx context.Context, story domain.Story, content domain.FetchedContent) (domain.Summary, error)
}
