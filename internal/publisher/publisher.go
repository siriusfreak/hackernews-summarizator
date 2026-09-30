package publisher

import (
	"context"
	"hackernews-summarizator/internal/domain"
)

type Publisher interface {
	// Publish posts the summary to the channel and returns the post's
	// message id (0 when the channel did not say). The id is stored with the
	// story: its deep dive is announced as a reply to the post, and the
	// post's research button turns into a link to it.
	Publish(ctx context.Context, summary domain.Summary) (int64, error)
}
