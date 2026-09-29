package source

import (
	"context"
	"hackernews-summarizator/internal/domain"
)

type NewsSource interface {
	Name() string
	TopStories(ctx context.Context, n int) ([]domain.Story, error)
}
