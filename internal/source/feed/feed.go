// Package feed turns RSS and Atom feeds into news sources: blogs, release
// notes, niche news. A feed has no votes, so the list of feeds is the
// filter: each one is there because almost everything it posts is worth a
// line in the report, and include/exclude patterns trim the rest (patch
// releases, paywalled items).
package feed

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/web"
)

//go:embed feeds.json
var defaultFeeds []byte

// Config is one feed of the list (feeds.json).
type Config struct {
	// Name is the stored source name: [a-z0-9-], at most 20 characters (it
	// goes into the research button's 64-byte callback data).
	Name    string `json:"name"`
	Label   string `json:"label"`
	URL     string `json:"url"`
	Section string `json:"section"`
	// Interval between polls; default 1h.
	Interval string `json:"interval,omitempty"`
	// MaxAge drops older items, so a new feed does not flood the first
	// report with its archive; default 72h.
	MaxAge string `json:"max_age,omitempty"`
	// MaxPerPoll is how many new items one poll takes, newest first;
	// default 3.
	MaxPerPoll int `json:"max_per_poll,omitempty"`
	// Include, when set, keeps only titles matching it; Exclude drops
	// titles matching it. Go regexps, (?i) for case-insensitive.
	Include string `json:"include,omitempty"`
	Exclude string `json:"exclude,omitempty"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9-]{1,20}$`)

// Source is one feed.
type Source struct {
	cfg      Config
	interval time.Duration
	maxAge   time.Duration
	include  *regexp.Regexp
	exclude  *regexp.Regexp
	now      func() time.Time
	fetch    func(ctx context.Context, url string) ([]byte, error)
}

// Load reads the feed list: path when set, the built-in one otherwise.
func Load(path string) ([]*Source, error) {
	data := defaultFeeds
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("feeds: %w", err)
		}
		data = b
	}
	var cfgs []Config
	if err := json.Unmarshal(data, &cfgs); err != nil {
		return nil, fmt.Errorf("feeds: %w", err)
	}
	seen := map[string]bool{}
	out := make([]*Source, 0, len(cfgs))
	for _, c := range cfgs {
		if seen[c.Name] {
			return nil, fmt.Errorf("feeds: %q twice", c.Name)
		}
		seen[c.Name] = true
		s, err := New(c)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// New checks c and builds its source.
func New(c Config) (*Source, error) {
	if !nameRE.MatchString(c.Name) {
		return nil, fmt.Errorf("feed %q: name must be [a-z0-9-], 1-20 characters", c.Name)
	}
	if c.URL == "" {
		return nil, fmt.Errorf("feed %q: no url", c.Name)
	}
	known := false
	for _, s := range source.Sections {
		known = known || s == c.Section
	}
	if !known {
		return nil, fmt.Errorf("feed %q: section %q is none of %v", c.Name, c.Section, source.Sections)
	}
	s := &Source{cfg: c, interval: time.Hour, maxAge: 72 * time.Hour, now: time.Now, fetch: web.Get}
	var err error
	if c.Interval != "" {
		if s.interval, err = time.ParseDuration(c.Interval); err != nil {
			return nil, fmt.Errorf("feed %q: interval: %w", c.Name, err)
		}
	}
	if c.MaxAge != "" {
		if s.maxAge, err = time.ParseDuration(c.MaxAge); err != nil {
			return nil, fmt.Errorf("feed %q: max_age: %w", c.Name, err)
		}
	}
	if s.cfg.MaxPerPoll <= 0 {
		s.cfg.MaxPerPoll = 3
	}
	if c.Include != "" {
		if s.include, err = regexp.Compile(c.Include); err != nil {
			return nil, fmt.Errorf("feed %q: include: %w", c.Name, err)
		}
	}
	if c.Exclude != "" {
		if s.exclude, err = regexp.Compile(c.Exclude); err != nil {
			return nil, fmt.Errorf("feed %q: exclude: %w", c.Name, err)
		}
	}
	if s.cfg.Label == "" {
		s.cfg.Label = c.Name
	}
	return s, nil
}

func (s *Source) Name() string { return s.cfg.Name }

func (s *Source) Info() source.Info {
	return source.Info{Name: s.cfg.Name, Label: s.cfg.Label, Section: s.cfg.Section, Interval: s.interval}
}

// TopStories returns up to MaxPerPoll items newer than MaxAge that pass the
// patterns, newest first. An item with no date counts as new: the store
// remembers what was taken, so it is taken once.
func (s *Source) TopStories(ctx context.Context, _ int) ([]domain.Story, error) {
	body, err := s.fetch(ctx, s.cfg.URL)
	if err != nil {
		return nil, err
	}
	items, err := Parse(body)
	if err != nil {
		return nil, fmt.Errorf("feed %s: %w", s.cfg.Name, err)
	}
	cutoff := s.now().Add(-s.maxAge)
	var keep []Item
	for _, it := range items {
		if !it.Published.IsZero() && it.Published.Before(cutoff) {
			continue
		}
		if s.include != nil && !s.include.MatchString(it.Title) {
			continue
		}
		if s.exclude != nil && s.exclude.MatchString(it.Title) {
			continue
		}
		keep = append(keep, it)
	}
	sort.SliceStable(keep, func(i, j int) bool { return keep[i].Published.After(keep[j].Published) })
	if len(keep) > s.cfg.MaxPerPoll {
		keep = keep[:s.cfg.MaxPerPoll]
	}
	out := make([]domain.Story, 0, len(keep))
	for _, it := range keep {
		out = append(out, domain.Story{
			SourceName: s.cfg.Name, ExternalID: ItemID(it.ID), Title: it.Title, URL: it.Link,
			PostedAt: it.Published,
		})
	}
	return out, nil
}

// ItemID is the stored id of an item: a short hash of its guid, which can be
// any length and any characters.
func ItemID(guid string) string {
	h := sha256.Sum256([]byte(guid))
	return hex.EncodeToString(h[:6])
}
