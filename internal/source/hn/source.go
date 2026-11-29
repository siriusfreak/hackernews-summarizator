package hn

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

type Source struct {
	client *Client
	logger *slog.Logger
	// minPoints > 0 takes the stories of the last day with that many points
	// (Algolia) instead of the top n of the front page; the front page is
	// still read when Algolia fails.
	minPoints int
}

func NewSource(logger *slog.Logger) *Source {
	return &Source{
		client: NewClient(),
		logger: logger,
	}
}

// WithMinPoints switches the source to "at least minPoints in the last day".
func (s *Source) WithMinPoints(minPoints int) *Source {
	s.minPoints = minPoints
	return s
}

func (s *Source) Name() string {
	return "hackernews"
}

// Info: a story worth reading on HN has a few hundred points.
func (s *Source) Info() source.Info {
	return source.Info{Name: "hackernews", Label: "HN", Section: source.SectionDiscussed, Ref: 400}
}

func (s *Source) TopStories(ctx context.Context, n int) ([]domain.Story, error) {
	if s.minPoints > 0 {
		stories, err := s.popular(ctx, s.minPoints)
		if err == nil {
			return stories, nil
		}
		s.logger.Warn("hn: algolia failed, reading the front page", "err", err)
	}
	return s.front(ctx, n)
}

func (s *Source) front(ctx context.Context, n int) ([]domain.Story, error) {
	ids, err := s.client.TopStoryIDs(ctx)
	if err != nil {
		return nil, err
	}

	if len(ids) > n {
		ids = ids[:n]
	}

	stories := make([]domain.Story, len(ids))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(5)

	for i, id := range ids {
		g.Go(func() error {
			item, err := s.client.GetItem(ctx, id)
			if err != nil {
				s.logger.Warn("failed to fetch HN item", "id", id, "err", err)
				return nil // skip, don't fail entire batch
			}

			stories[i] = domain.Story{
				SourceName:  "hackernews",
				ExternalID:  fmt.Sprintf("%d", item.ID),
				Title:       item.Title,
				URL:         item.URL,
				DiscussURL:  fmt.Sprintf("https://news.ycombinator.com/item?id=%d", item.ID),
				Score:       item.Score,
				NumComments: item.Descendants,
				PostedAt:    time.Unix(item.Time, 0),
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	// Filter out empty stories (failed fetches)
	result := make([]domain.Story, 0, len(stories))
	for _, st := range stories {
		if st.ExternalID != "" {
			result = append(result, st)
		}
	}

	return result, nil
}
