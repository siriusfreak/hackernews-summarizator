package source

import (
	"context"
	"time"

	"hackernews-summarizator/internal/domain"
)

type NewsSource interface {
	Name() string
	TopStories(ctx context.Context, n int) ([]domain.Story, error)
}

// Report sections, in the order the report lists them.
const (
	SectionDiscussed = "discussed" // aggregators with votes: Hacker News, Lobsters, ...
	SectionPapers    = "papers"
	SectionBlogs     = "blogs"
	SectionReleases  = "releases"
	SectionSecurity  = "security"
	SectionRu        = "ru"
)

// SectionMulti is the report's first section: stories more than one source
// brought. No source is in it by itself.
const SectionMulti = "multi"

// Sections is every section a source may name, in report order.
var Sections = []string{SectionDiscussed, SectionPapers, SectionBlogs, SectionReleases, SectionSecurity, SectionRu}

// SectionTitles are the report's section headings.
var SectionTitles = map[string]string{
	SectionMulti:     "🔥 Обсуждают в нескольких местах",
	SectionDiscussed: "💬 Обсуждают",
	SectionPapers:    "📄 Исследования",
	SectionBlogs:     "✍️ Блоги",
	SectionReleases:  "📦 Релизы",
	SectionSecurity:  "🛡 Безопасность и блокировки",
	SectionRu:        "🇷🇺 По-русски",
}

// Info describes a source to the report and the scheduler.
type Info struct {
	Name  string // NewsSource.Name, the stored source_name
	Label string // shown on discussion links and blog items ("HN", "Lobsters", "Simon Willison")
	// Section is where the report lists its stories.
	Section string
	// Ref is a typical score+2*comments of a story worth reading there: a
	// story's heat in the ranking is its own over Ref, so 300 points on HN
	// and 40 on Lobsters weigh alike. 0 = no votes (a feed): heat 1.
	Ref int
	// Interval is the least time between two polls (0 = every run).
	Interval time.Duration
}

// Described is a NewsSource that describes itself; one that does not is a
// discussion source named after itself, polled every run.
type Described interface {
	Info() Info
}

// InfoOf describes s.
func InfoOf(s NewsSource) Info {
	if d, ok := s.(Described); ok {
		i := d.Info()
		if i.Name == "" {
			i.Name = s.Name()
		}
		if i.Label == "" {
			i.Label = i.Name
		}
		if i.Section == "" {
			i.Section = SectionDiscussed
		}
		return i
	}
	return Info{Name: s.Name(), Label: s.Name(), Section: SectionDiscussed}
}
