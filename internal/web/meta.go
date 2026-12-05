package web

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
)

// Link previews (Telegram, Slack, messengers) fetch the page and read its
// <head>. They do not run JavaScript, so a client-rendered SPA looks empty to
// them: no title, no description, no preview card. These helpers rewrite the
// served index.html with per-page metadata so a shared link previews properly.

var (
	titleRe = regexp.MustCompile(`(?is)<title>.*?</title>`)
	descRe  = regexp.MustCompile(`(?is)<meta\s+name="description"[^>]*>`)
	headRe  = regexp.MustCompile(`(?i)</head>`)
	rootRe  = regexp.MustCompile(`(?is)<div id="root">\s*</div>`)

	storyPathRe  = regexp.MustCompile(`^/stories/([^/]+)/([^/]+)/?$`)
	digestPathRe = regexp.MustCompile(`^/digests/([^/]+)/?$`)
)

type pageMeta struct {
	Title       string
	Description string
	URL         string
	Type        string // "article" or "website"
	Published   time.Time
	// Body is the article rendered as semantic HTML. Neither the link-preview
	// crawler nor Telegram's Instant View parser runs JavaScript, so the text
	// has to exist in the served HTML — React replaces it on mount.
	Body string
}

// bulletPrefixes are the markers the writer actually produces. The prompt asks
// for "- ", but models drift to "* " and "• "; treating only one of them as a
// bullet turns a list into a wall of paragraphs.
var bulletPrefixes = []string{"- ", "* ", "• ", "– "}

func bulletText(line string) (string, bool) {
	for _, p := range bulletPrefixes {
		if strings.HasPrefix(line, p) {
			return strings.TrimSpace(strings.TrimPrefix(line, p)), true
		}
	}
	return "", false
}

// urlRe matches bare links in the prose (the "Ссылки по теме" section lists
// them as plain text). Telegram auto-links them in a post; a web page does not.
var urlRe = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `]+`)

// linkify escapes a line and turns bare URLs inside it into anchors.
func linkify(line string) string {
	var b strings.Builder
	last := 0
	for _, loc := range urlRe.FindAllStringIndex(line, -1) {
		raw := line[loc[0]:loc[1]]
		url := strings.TrimRight(raw, `.,;:!?)»"']`)

		b.WriteString(html.EscapeString(line[last:loc[0]]))
		b.WriteString(`<a href="` + html.EscapeString(url) + `">` + html.EscapeString(url) + `</a>`)
		b.WriteString(html.EscapeString(raw[len(url):])) // trailing punctuation
		last = loc[1]
	}
	b.WriteString(html.EscapeString(line[last:]))
	return b.String()
}

// renderBody turns the stored plain-text format ("## " headings, "- " bullets,
// blank-line paragraphs) into the semantic markup an IV template can match.
func renderBody(title string, published time.Time, text string, sources []domain.RelatedLink) string {
	var b strings.Builder
	b.WriteString(`<article>`)
	b.WriteString("<h1>" + html.EscapeString(title) + "</h1>")
	if !published.IsZero() {
		b.WriteString(`<time datetime="` + published.Format(time.RFC3339) + `">` +
			html.EscapeString(published.Format("02.01.2006 15:04")) + `</time>`)
	}

	inList := false
	closeList := func() {
		if inList {
			b.WriteString("</ul>")
			inList = false
		}
	}
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "":
			closeList()
		case strings.HasPrefix(line, "## "):
			closeList()
			b.WriteString("<h2>" + html.EscapeString(strings.TrimPrefix(line, "## ")) + "</h2>")
		default:
			if item, ok := bulletText(line); ok {
				if !inList {
					b.WriteString("<ul>")
					inList = true
				}
				b.WriteString("<li>" + linkify(item) + "</li>")
				continue
			}
			closeList()
			b.WriteString("<p>" + linkify(line) + "</p>")
		}
	}
	closeList()

	if len(sources) > 0 {
		b.WriteString("<h2>Источники</h2><ul>")
		for _, s := range sources {
			if !strings.HasPrefix(s.URL, "http://") && !strings.HasPrefix(s.URL, "https://") {
				continue
			}
			b.WriteString(`<li><a href="` + html.EscapeString(s.URL) + `">` +
				html.EscapeString(s.Title) + `</a></li>`)
		}
		b.WriteString("</ul>")
	}
	b.WriteString("</article>")
	return b.String()
}

// withMeta injects metadata for the requested route into the HTML shell.
func (s *Server) withMeta(r *http.Request, index []byte) []byte {
	meta := s.metaFor(r)
	if meta.Title == "" {
		return index
	}

	doc := string(index)
	doc = titleRe.ReplaceAllString(doc, "<title>"+html.EscapeString(meta.Title)+"</title>")
	doc = descRe.ReplaceAllString(doc, `<meta name="description" content="`+html.EscapeString(meta.Description)+`">`)

	var tags strings.Builder
	add := func(property, content string) {
		if content == "" {
			return
		}
		tags.WriteString(fmt.Sprintf("\n    <meta property=\"%s\" content=\"%s\">",
			property, html.EscapeString(content)))
	}
	add("og:title", meta.Title)
	add("og:description", meta.Description)
	add("og:type", meta.Type)
	add("og:url", meta.URL)
	add("og:site_name", "HN Digest")
	add("og:locale", "ru_RU")
	if !meta.Published.IsZero() {
		add("article:published_time", meta.Published.Format(time.RFC3339))
	}
	tags.WriteString("\n    <meta name=\"twitter:card\" content=\"summary\">")
	tags.WriteString("\n    <meta name=\"twitter:title\" content=\"" + html.EscapeString(meta.Title) + "\">")
	tags.WriteString("\n    <meta name=\"twitter:description\" content=\"" + html.EscapeString(meta.Description) + "\">")

	doc = headRe.ReplaceAllString(doc, tags.String()+"\n  </head>")

	// React replaces this on mount; until then (and for crawlers that never run
	// JS) the article is present in the served HTML.
	if meta.Body != "" {
		doc = rootRe.ReplaceAllString(doc, `<div id="root">`+meta.Body+`</div>`)
	}
	return []byte(doc)
}

func (s *Server) metaFor(r *http.Request) pageMeta {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	path := r.URL.Path
	base := s.siteBaseURL(r)

	if m := storyPathRe.FindStringSubmatch(path); m != nil {
		story, err := s.store.StoryByID(ctx, m[1], m[2])
		if err == nil {
			var sources []domain.RelatedLink
			if story.ArticleURL != "" {
				sources = append(sources, domain.RelatedLink{Title: "Оригинал статьи", URL: story.ArticleURL})
			}
			if story.DiscussURL != "" {
				sources = append(sources, domain.RelatedLink{Title: discussionTitle(story.SourceName), URL: story.DiscussURL})
			}
			return pageMeta{
				Title:       story.Title,
				Description: truncateRunes(tldr(story.Text), 300),
				URL:         base + path,
				Type:        "article",
				Published:   story.GeneratedAt,
				Body:        renderBody(story.Title, story.GeneratedAt, story.Text, sources),
			}
		}
	}

	if m := digestPathRe.FindStringSubmatch(path); m != nil {
		d, _, _, err := s.store.DigestBySlug(ctx, m[1])
		if err == nil {
			return pageMeta{
				Title:       d.Title,
				Description: preview(d.Article, 300),
				URL:         base + path,
				Type:        "article",
				Published:   d.PublishedAt,
				Body:        renderBody(d.Title, d.PublishedAt, d.Article, d.Sources),
			}
		}
	}

	switch {
	case path == "/" || path == "":
		return pageMeta{
			Title:       "HN Digest — дайджест технических новостей",
			Description: "Главное из Hacker News на русском: разборы обсуждений и дважды в день — обзор дня.",
			URL:         base + "/",
			Type:        "website",
		}
	case strings.HasPrefix(path, "/digests"):
		return pageMeta{
			Title:       "Дайджесты — HN Digest",
			Description: "Архив ежедневных обзоров: что обсуждали в Hacker News и почему это важно.",
			URL:         base + path,
			Type:        "website",
		}
	case strings.HasPrefix(path, "/stories"):
		return pageMeta{
			Title:       "Материалы — HN Digest",
			Description: "Разборы статей и обсуждений Hacker News на русском языке.",
			URL:         base + path,
			Type:        "website",
		}
	}
	return pageMeta{}
}

// siteBaseURL prefers the configured public origin and falls back to the
// request's own host, so previews work behind any hostname.
func (s *Server) siteBaseURL(r *http.Request) string {
	if s.baseURL != "" {
		return strings.TrimRight(s.baseURL, "/")
	}
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") == "" {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

// discussionTitle names a story's discussion link after where it is.
func discussionTitle(source string) string {
	switch source {
	case "hackernews":
		return "Обсуждение на Hacker News"
	case "lobsters":
		return "Обсуждение на Lobsters"
	case "lemmy":
		return "Обсуждение на Lemmy"
	case "hfpapers":
		return "Обсуждение на Hugging Face"
	}
	return "Обсуждение"
}
