package hn

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source/web"
)

const algoliaURL = "https://hn.algolia.com/api/v1/search_by_date"

type algoliaHit struct {
	ObjectID    string `json:"objectID"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Points      int    `json:"points"`
	NumComments int    `json:"num_comments"`
	CreatedAtI  int64  `json:"created_at_i"`
}

// popular asks Algolia for the stories of the last day with at least
// minPoints: "worth reading", where topstories is "on the front page right
// now" and lets a story in on a momentary spike. The ids are Hacker News'
// own, so the stories are the same rows as before.
func (s *Source) popular(ctx context.Context, minPoints int) ([]domain.Story, error) {
	since := time.Now().Add(-24 * time.Hour).Unix()
	q := url.Values{
		"tags":           {"story"},
		"numericFilters": {fmt.Sprintf("points>=%d,created_at_i>%d", minPoints, since)},
		"hitsPerPage":    {"100"},
	}
	var resp struct {
		Hits []algoliaHit `json:"hits"`
	}
	if err := web.JSON(ctx, algoliaURL+"?"+q.Encode(), &resp); err != nil {
		return nil, err
	}
	out := make([]domain.Story, 0, len(resp.Hits))
	for _, h := range resp.Hits {
		if _, err := strconv.ParseInt(h.ObjectID, 10, 64); err != nil || h.Title == "" {
			continue
		}
		out = append(out, domain.Story{
			SourceName:  "hackernews",
			ExternalID:  h.ObjectID,
			Title:       h.Title,
			URL:         h.URL,
			DiscussURL:  "https://news.ycombinator.com/item?id=" + h.ObjectID,
			Score:       h.Points,
			NumComments: h.NumComments,
			PostedAt:    time.Unix(h.CreatedAtI, 0),
		})
	}
	return out, nil
}
