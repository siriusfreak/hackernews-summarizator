package podcast

import (
	"regexp"
	"strings"
)

// articleParts is the digest article cut the way the writer consumes it. The
// digest generator always writes intro, "## " sections and an
// "## Что это значит дальше" outro; phase-2 story articles share the shape.
type articleParts struct {
	Intro    string
	Sections []articleSection
	Outro    string // body of the "Что это значит…" block; "" when absent
}

type articleSection struct {
	Heading string
	Body    string
}

// Only level-2 headings split the article: "### " sub-headings stay inside
// their section.
var articleHeadingRe = regexp.MustCompile(`(?m)^## +(.+)$`)

// outroPrefix marks the closing block. Only the LAST section can be the outro:
// a mid-article heading that happens to start the same way is a topic.
const outroPrefix = "что это значит"

func splitArticle(article string) articleParts {
	article = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(article)
	locs := articleHeadingRe.FindAllStringSubmatchIndex(article, -1)
	if len(locs) == 0 {
		return articleParts{Intro: strings.TrimSpace(article)}
	}
	p := articleParts{Intro: strings.TrimSpace(article[:locs[0][0]])}
	for i, loc := range locs {
		end := len(article)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		p.Sections = append(p.Sections, articleSection{
			Heading: strings.TrimSpace(article[loc[2]:loc[3]]),
			Body:    strings.TrimSpace(article[loc[1]:end]),
		})
	}
	last := p.Sections[len(p.Sections)-1]
	if strings.HasPrefix(strings.ToLower(last.Heading), outroPrefix) {
		p.Outro = last.Body
		p.Sections = p.Sections[:len(p.Sections)-1]
	}
	return p
}
