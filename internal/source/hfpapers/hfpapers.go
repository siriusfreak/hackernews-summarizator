// Package hfpapers reads Hugging Face Daily Papers: arXiv as picked and
// voted on by people, where arXiv itself is hundreds of papers a day with no
// signal.
package hfpapers

import (
	"context"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

const papersURL = "https://huggingface.co/api/daily_papers?limit=100"

type Source struct {
	minUpvotes int
	url        string
}

func New(minUpvotes int) *Source { return &Source{minUpvotes: minUpvotes, url: papersURL} }

func (s *Source) Name() string { return "hfpapers" }

func (s *Source) Info() source.Info {
	return source.Info{Name: "hfpapers", Label: "HF Papers", Section: source.SectionResearch, Ref: 80, Interval: time.Hour}
}

type entry struct {
	Paper struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Upvotes int    `json:"upvotes"`
	} `json:"paper"`
	NumComments int       `json:"numComments"`
	PublishedAt time.Time `json:"publishedAt"`
}

func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	var list []entry
	if err := web.JSON(ctx, s.url, &list); err != nil {
		return nil, err
	}
	var out []domain.Story
	for _, e := range list {
		p := e.Paper
		if p.ID == "" || p.Title == "" || p.Upvotes < s.minUpvotes {
			continue
		}
		out = append(out, domain.Story{
			SourceName: "hfpapers", ExternalID: p.ID, Title: p.Title,
			URL:        "https://arxiv.org/abs/" + p.ID,
			DiscussURL: "https://huggingface.co/papers/" + p.ID,
			Score:      p.Upvotes, NumComments: e.NumComments, PostedAt: e.PublishedAt,
			SkipComments: true,
		})
	}
	return out, nil
}
