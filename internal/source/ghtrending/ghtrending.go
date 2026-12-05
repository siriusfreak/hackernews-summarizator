// Package ghtrending reads github.com/trending: the repositories gaining
// stars fastest today, overall and per language. GitHub has no API for it
// and every mirror of it died in 2025-2026; the page is server-rendered
// HTML, read a few times a day with an honest User-Agent.
package ghtrending

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

const baseURL = "https://github.com/trending"

// Repo is one row of the trending page.
type Repo struct {
	FullName    string // "owner/name"
	Description string
	Language    string
	Stars       int
	StarsToday  int
}

// Page is one trending page and the stars of the day a repository needs on
// it: the page of all languages counts in hundreds, Go's in tens.
type Page struct {
	Language string // "" = all languages
	MinStars int
}

type Source struct {
	pages []Page
	base  string
	fetch func(ctx context.Context, url string) ([]byte, error)
}

// New reads the daily trending pages.
func New(pages []Page) *Source {
	return &Source{pages: pages, base: baseURL, fetch: web.Get}
}

// ParsePages reads "all:300,go:30,...".
func ParsePages(raw string) ([]Page, error) {
	var out []Page
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lang, min, ok := strings.Cut(part, ":")
		n, err := strconv.Atoi(min)
		if !ok || err != nil || n < 0 || lang == "" {
			return nil, fmt.Errorf("%q is not language:minStars", part)
		}
		if lang = strings.ToLower(lang); lang == "all" {
			lang = ""
		}
		out = append(out, Page{Language: lang, MinStars: n})
	}
	return out, nil
}

func (s *Source) Name() string { return "ghtrending" }

func (s *Source) Info() source.Info {
	return source.Info{Name: "ghtrending", Label: "GitHub Trending", Section: source.SectionDev, Ref: 300, Interval: 6 * time.Hour}
}

// TopStories reads every page; a repository on several of them is taken
// once. The story is the repository itself (the GitHub fetcher reads it as
// one), its score the stars of the day. A page that fails is skipped; all
// failing is an error, and so is a page that parses to nothing, which means
// GitHub changed the markup.
func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	seen := map[string]bool{}
	var out []domain.Story
	var errs []string
	for _, page := range s.pages {
		u := s.base
		if page.Language != "" {
			u += "/" + page.Language
		}
		body, err := s.fetch(ctx, u+"?since=daily")
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		repos, err := Parse(body)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", u, err))
			continue
		}
		for _, r := range repos {
			key := strings.ToLower(r.FullName)
			if seen[key] || r.StarsToday < page.MinStars {
				continue
			}
			seen[key] = true
			title := r.FullName
			if r.Description != "" {
				title += ": " + r.Description
			}
			if rs := []rune(title); len(rs) > 200 {
				title = string(rs[:200]) + "…"
			}
			h := sha256.Sum256([]byte(key))
			out = append(out, domain.Story{
				SourceName: "ghtrending", ExternalID: hex.EncodeToString(h[:6]), Title: title,
				URL: "https://github.com/" + r.FullName, Score: r.StarsToday, PostedAt: time.Now(),
			})
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("github trending: %s", strings.Join(errs, "; "))
	}
	return out, nil
}

var starsTodayRE = regexp.MustCompile(`([\d,]+)\s+stars?\s+today`)

// Parse reads the repositories of a trending page.
func Parse(body []byte) ([]Repo, error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	var repos []Repo
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "article" && hasClass(n, "Box-row") {
			if r, ok := parseRow(n); ok {
				repos = append(repos, r)
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if len(repos) == 0 {
		return nil, fmt.Errorf("no repositories on the page (has the markup changed?)")
	}
	return repos, nil
}

func parseRow(row *html.Node) (Repo, bool) {
	var r Repo
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch {
			case n.Data == "h2":
				if a := first(n, "a"); a != nil {
					r.FullName = strings.Trim(attr(a, "href"), "/")
				}
			case n.Data == "p" && hasClass(n, "col-9") && r.Description == "":
				r.Description = text(n)
			case attr(n, "itemprop") == "programmingLanguage":
				r.Language = text(n)
			case n.Data == "a" && strings.HasSuffix(attr(n, "href"), "/stargazers"):
				r.Stars = number(text(n))
			}
		}
		if n.Type == html.TextNode {
			if m := starsTodayRE.FindStringSubmatch(n.Data); m != nil {
				r.StarsToday = number(m[1])
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(row)
	return r, strings.Count(r.FullName, "/") == 1
}

func hasClass(n *html.Node, class string) bool {
	return strings.Contains(" "+attr(n, "class")+" ", " "+class+" ")
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func first(n *html.Node, tag string) *html.Node {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == tag {
			return c
		}
		if f := first(c, tag); f != nil {
			return f
		}
	}
	return nil
}

func text(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

func number(s string) int {
	n, _ := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(s), ",", ""))
	return n
}
