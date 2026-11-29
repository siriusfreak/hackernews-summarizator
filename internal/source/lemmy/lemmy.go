// Package lemmy reads communities of the Lemmy fediverse through one
// instance's API (no login): r/selfhosted and r/LocalLLaMA live on there
// since Reddit closed its API to bots. Votes and comments rank them.
package lemmy

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

// Community is one community and the score a post needs there.
type Community struct {
	Name     string // "selfhosted@lemmy.world"
	MinScore int
}

type Source struct {
	instance    string // "https://lemmy.world"
	communities []Community
}

func New(instance string, communities []Community) *Source {
	return &Source{instance: strings.TrimRight(instance, "/"), communities: communities}
}

func (s *Source) Name() string { return "lemmy" }

func (s *Source) Info() source.Info {
	return source.Info{Name: "lemmy", Label: "Lemmy", Section: source.SectionDiscussed, Ref: 150, Interval: time.Hour}
}

type postView struct {
	Post struct {
		ID        int64     `json:"id"`
		Name      string    `json:"name"`
		URL       string    `json:"url"`
		Published time.Time `json:"published"`
	} `json:"post"`
	Community struct {
		Name string `json:"name"`
	} `json:"community"`
	Counts struct {
		Score    int `json:"score"`
		Comments int `json:"comments"`
	} `json:"counts"`
}

var imageExt = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".mp4", ".webm"}

// TopStories reads each community's top posts of the day. An image post
// has nothing to summarize and is left out; a text post is its own article,
// with its comments on the same page.
func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	var out []domain.Story
	var errs []string
	for _, c := range s.communities {
		q := url.Values{"community_name": {c.Name}, "sort": {"TopDay"}, "limit": {"50"}}
		var resp struct {
			Posts []postView `json:"posts"`
		}
		if err := web.JSON(ctx, s.instance+"/api/v3/post/list?"+q.Encode(), &resp); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		for _, p := range resp.Posts {
			if p.Counts.Score < c.MinScore || p.Post.Name == "" || isImage(p.Post.URL) {
				continue
			}
			id := strconv.FormatInt(p.Post.ID, 10)
			page := s.instance + "/post/" + id
			st := domain.Story{
				SourceName: "lemmy", ExternalID: id, Title: p.Post.Name, URL: p.Post.URL,
				DiscussURL: page, Score: p.Counts.Score, NumComments: p.Counts.Comments, PostedAt: p.Post.Published,
			}
			if st.URL == "" {
				st.URL, st.DiscussURL = page, ""
			}
			out = append(out, st)
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("lemmy: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

func isImage(u string) bool {
	l := strings.ToLower(u)
	if i := strings.IndexAny(l, "?#"); i >= 0 {
		l = l[:i]
	}
	for _, e := range imageExt {
		if strings.HasSuffix(l, e) {
			return true
		}
	}
	return false
}
