package publisher

import (
	"context"
	"hackernews-summarizator/internal/domain"
)

type Publisher interface {
	Publish(ctx context.Context, summary domain.Summary) error
}
