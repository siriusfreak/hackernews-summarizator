// Package ghissues reads a GitHub repository used as a forum, through the
// issues API: net4people/bbs, where censorship researchers post their
// findings as issues. Each issue is the article; its comments are on its
// page.
package ghissues

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"encoding/json"
	"fmt"
	"io"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

type Source struct {
	name, label, repo string
	token             string
	maxAge            time.Duration
	http              *http.Client
}

// New reads repo ("owner/name") as source name. token is optional (60
// requests an hour without one; the source asks once an hour).
func New(name, label, repo, token string) *Source {
	return &Source{name: name, label: label, repo: repo, token: token, maxAge: 7 * 24 * time.Hour,
		http: &http.Client{Timeout: 20 * time.Second}}
}

func (s *Source) Name() string { return s.name }

func (s *Source) Info() source.Info {
	return source.Info{Name: s.name, Label: s.label, Section: source.SectionSecurity, Interval: time.Hour}
}

type issue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	HTMLURL     string    `json:"html_url"`
	Comments    int       `json:"comments"`
	CreatedAt   time.Time `json:"created_at"`
	PullRequest *struct{} `json:"pull_request"`
	Reactions   struct {
		Total int `json:"total_count"`
	} `json:"reactions"`
}

func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	u := "https://api.github.com/repos/" + s.repo + "/issues?state=all&sort=created&direction=desc&per_page=30"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", web.UserAgent)
	req.Header.Set("Accept", "application/vnd.github+json")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s issues: %s", s.repo, resp.Status)
	}
	var list []issue
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("%s issues: %w", s.repo, err)
	}
	cutoff := time.Now().Add(-s.maxAge)
	var out []domain.Story
	for _, is := range list {
		if is.PullRequest != nil || is.CreatedAt.Before(cutoff) || is.Title == "" {
			continue
		}
		out = append(out, domain.Story{
			SourceName: s.name, ExternalID: strconv.Itoa(is.Number), Title: is.Title, URL: is.HTMLURL,
			Score: is.Reactions.Total, NumComments: is.Comments, PostedAt: is.CreatedAt,
		})
	}
	return out, nil
}
