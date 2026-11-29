// Package lobsters reads lobste.rs/hottest.json. Lobsters asks not to be
// scraped (robots.txt, Content-Signal ai-input=no), so the source polls its
// feed rarely and never feeds its comment pages to the model: only the
// linked article is read, and the discussion is a link.
package lobsters

import (
	"context"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

const hottestURL = "https://lobste.rs/hottest.json"

type Source struct {
	minScore int
	url      string
}

// New takes the hottest stories with at least minScore.
func New(minScore int) *Source { return &Source{minScore: minScore, url: hottestURL} }

func (s *Source) Name() string { return "lobsters" }

func (s *Source) Info() source.Info {
	return source.Info{Name: "lobsters", Label: "Lobsters", Section: source.SectionDiscussed, Ref: 60, Interval: 30 * time.Minute}
}

type story struct {
	ShortID      string    `json:"short_id"`
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	Score        int       `json:"score"`
	CommentCount int       `json:"comment_count"`
	CommentsURL  string    `json:"comments_url"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	var list []story
	if err := web.JSON(ctx, s.url, &list); err != nil {
		return nil, err
	}
	var out []domain.Story
	for _, st := range list {
		// A text post has no article, and its page is the one not to read.
		if st.ShortID == "" || st.URL == "" || st.Score < s.minScore {
			continue
		}
		out = append(out, domain.Story{
			SourceName: "lobsters", ExternalID: st.ShortID, Title: st.Title, URL: st.URL,
			DiscussURL: st.CommentsURL, Score: st.Score, NumComments: st.CommentCount,
			PostedAt: st.CreatedAt, SkipComments: true,
		})
	}
	return out, nil
}
