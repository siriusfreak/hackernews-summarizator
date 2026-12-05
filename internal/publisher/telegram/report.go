package telegram

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/tglink"
)

// The feed report: one post listing the stories summarized since the last
// one, each with its main idea and links, instead of a post per story.
// Every story keeps its research button, numbered like the list.
const (
	// maxReportText is the budget for one report post's visible text, under
	// the Bot API's 4096 UTF-16 units; a longer list goes out as several
	// posts, numbered on.
	maxReportText = 3800
	// reportTeaserRunes clips each story's main idea: the list stays a list.
	reportTeaserRunes = 220
	// reportButtonsPerRow lays the numbered buttons out in rows.
	reportButtonsPerRow = 5
)

// ReportItemsFunc lists the numbered stories of a report post with their
// deep dives (the store's ReportItems); empty for any other post.
type ReportItemsFunc func(ctx context.Context, messageID int64) ([]domain.ReportItem, error)

// WithReportItems lets SetPostButtonURL tell a report post from a story's
// own post: a report has a button per story, and turning one into a link
// must keep the others.
func WithReportItems(fn ReportItemsFunc) Option {
	return func(c *Client) { c.reportItems = fn }
}

// ReportPost is one post of a report and the stories it lists.
type ReportPost struct {
	MessageID int64
	Stories   []domain.Summary
}

// PublishReport posts the stories (in the given order, numbered from 1) under
// header, split into as many posts as the text limit needs. Each story's
// ReportPos is set to its number. It stops at the first post that fails and
// returns the posts sent before it with the error; the caller hands the
// stories not in them back to the queue.
func (c *Client) PublishReport(ctx context.Context, header string, stories []domain.Summary) ([]ReportPost, error) {
	var posts []ReportPost
	for i := range stories {
		stories[i].ReportPos = i + 1
	}
	for _, chunk := range c.reportChunks(header, stories) {
		msg := sendMessageRequest{
			ChatID:                c.chatID,
			Text:                  c.reportText(header, chunk, len(posts) > 0),
			ParseMode:             "HTML",
			DisableWebPagePreview: true,
		}
		if c.researchButton {
			items := make([]domain.ReportItem, 0, len(chunk))
			for _, s := range chunk {
				items = append(items, domain.ReportItem{Pos: s.ReportPos, Source: s.SourceName, ExternalID: s.StoryID})
			}
			msg.ReplyMarkup = c.reportKeyboard(items)
		}
		id, err := c.sendReturningID(ctx, msg)
		if err != nil {
			return posts, err
		}
		posts = append(posts, ReportPost{MessageID: id, Stories: chunk})
	}
	return posts, nil
}

// reportChunks splits the stories into posts whose visible text fits
// maxReportText. A story always goes somewhere: one too long for a post of
// its own is clipped by its teaser limit long before that.
func (c *Client) reportChunks(header string, stories []domain.Summary) [][]domain.Summary {
	var chunks [][]domain.Summary
	var cur []domain.Summary
	for _, s := range stories {
		next := append(slices.Clone(cur), s)
		if len(cur) > 0 && visibleLen(c.reportText(header, next, len(chunks) > 0)) > maxReportText {
			chunks = append(chunks, cur)
			next = []domain.Summary{s}
		}
		cur = next
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

// reportText is one post: the header, then the stories under their section
// headings (repeated at the top of a continuation).
func (c *Client) reportText(header string, stories []domain.Summary, continued bool) string {
	parts := []string{header}
	if continued {
		parts[0] += " (продолжение)"
	}
	section := "\x00"
	for _, s := range stories {
		if s.Section != section {
			section = s.Section
			if t := source.SectionTitles[section]; t != "" {
				parts = append(parts, "<b>"+escapeHTML(t)+"</b>")
			}
		}
		parts = append(parts, c.reportItem(s))
	}
	return strings.Join(parts, "\n\n")
}

// reportItem renders one story: its number and headline (a link to its page
// on the site), the main idea, the article, and every place it is
// discussed, named after its source. A story with no discussion page (a
// blog post, a release) names its source instead.
func (c *Client) reportItem(s domain.Summary) string {
	title := escapeHTML(s.Title)
	if page := c.storyPage(s); page != "" {
		// Through t.me/iv the tap opens the page in Instant View, as the
		// preview card of a story's own post did; plain URL without a hash.
		title = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(tglink.InstantView(page, c.ivRHash)), title)
	}
	mark := ""
	if s.Places > 1 {
		mark += "🔥 "
	}
	if s.Resurfaced {
		mark += "🔁 "
	}
	out := fmt.Sprintf("<b>%d.</b> %s%s", s.ReportPos, mark, title)
	if idea := teaserN(s.Text, reportTeaserRunes); idea != "" {
		out += "\n" + escapeHTML(idea)
	}
	var links []string
	if s.ArticleURL != "" {
		links = append(links, fmt.Sprintf(`<a href="%s">статья</a>`, html.EscapeString(s.ArticleURL)))
	}
	named := false
	place := func(src, u string) {
		if u == "" {
			return
		}
		links = append(links, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(u), escapeHTML(c.label(src))))
		named = named || src == s.SourceName
	}
	place(s.SourceName, s.DiscussURL)
	for _, d := range s.Discussions {
		place(d.Source, d.URL)
	}
	if !named && s.SourceName != "" {
		links = append(links, "<i>"+escapeHTML(c.label(s.SourceName))+"</i>")
	}
	if len(links) > 0 {
		out += "\n" + strings.Join(links, " · ")
	}
	for _, r := range s.Related {
		out += "\n" + c.relatedLine(r)
	}
	return out
}

// relatedLine is a story about the same event, folded under the lead: its
// headline links its article (its page here when it has none), then where it
// is discussed.
func (c *Client) relatedLine(r domain.Summary) string {
	href := r.ArticleURL
	if href == "" {
		href = tglink.InstantView(c.storyPage(r), c.ivRHash)
	}
	title := escapeHTML(r.Title)
	if href != "" {
		title = fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(href), title)
	}
	parts := []string{"Также: " + title}
	if r.DiscussURL != "" {
		parts = append(parts, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(r.DiscussURL), escapeHTML(c.label(r.SourceName))))
	} else if r.SourceName != "" {
		parts = append(parts, "<i>"+escapeHTML(c.label(r.SourceName))+"</i>")
	}
	for _, d := range r.Discussions {
		if d.URL != "" {
			parts = append(parts, fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(d.URL), escapeHTML(c.label(d.Source))))
		}
	}
	return strings.Join(parts, " · ")
}

// label is a source's name as the report shows it.
func (c *Client) label(src string) string {
	if l := c.sourceLabels[src]; l != "" {
		return l
	}
	if src == "hackernews" {
		return "обсуждение"
	}
	return src
}

// WithSourceLabels names the sources on the report's links ("HN",
// "Lobsters", "Simon Willison").
func WithSourceLabels(labels map[string]string) Option {
	return func(c *Client) { c.sourceLabels = labels }
}

func (c *Client) storyPage(s domain.Summary) string {
	if c.siteBaseURL == "" || s.SourceName == "" || s.StoryID == "" {
		return ""
	}
	return fmt.Sprintf("%s/stories/%s/%s", strings.TrimRight(c.siteBaseURL, "/"), s.SourceName, s.StoryID)
}

// reportKeyboard is a button per story, labelled with its number: «🔎 N»
// orders the deep dive, «📖 N» (once it has a slug) opens it. A story that
// cannot be encoded as callback_data gets no button rather than failing the
// post.
func (c *Client) reportKeyboard(items []domain.ReportItem) *inlineKeyboardMarkup {
	var rows [][]inlineKeyboardButton
	var row []inlineKeyboardButton
	for _, it := range items {
		num := strconv.Itoa(it.Pos)
		var b inlineKeyboardButton
		if it.DigestSlug != "" && c.siteBaseURL != "" {
			b = inlineKeyboardButton{Text: "📖 " + num,
				URL: strings.TrimRight(c.siteBaseURL, "/") + "/digests/" + url.PathEscape(it.DigestSlug)}
		} else if data, ok := ResearchCallbackData(it.Source, it.ExternalID); ok {
			b = inlineKeyboardButton{Text: "🔎 " + num, CallbackData: data}
		} else {
			continue
		}
		row = append(row, b)
		if len(row) == reportButtonsPerRow {
			rows, row = append(rows, row), nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return &inlineKeyboardMarkup{InlineKeyboard: rows}
}

// refreshReportKeyboard rebuilds a report post's keyboard from the store.
// handled is false when messageID is not a report post.
func (c *Client) refreshReportKeyboard(ctx context.Context, messageID int64) (handled bool, err error) {
	if c.reportItems == nil {
		return false, nil
	}
	items, err := c.reportItems(ctx, messageID)
	if err != nil {
		return true, fmt.Errorf("report post %d: %w", messageID, err)
	}
	if len(items) == 0 {
		return false, nil
	}
	kb := c.reportKeyboard(items)
	if kb == nil {
		return true, nil
	}
	return true, c.editReplyMarkup(ctx, messageID, *kb)
}

var tagRE = regexp.MustCompile(`<[^>]*>`)

// visibleLen is the length Telegram counts for an HTML message: the text
// without tags, entities decoded, in UTF-16 units.
func visibleLen(s string) int {
	return len(utf16.Encode([]rune(html.UnescapeString(tagRE.ReplaceAllString(s, "")))))
}

// Teaser is the main idea of a summary (its TL;DR line), clipped to
// maxRunes: what the report shows and the classifier reads.
func Teaser(text string, maxRunes int) string { return teaserN(text, maxRunes) }

// RuPlural picks the Russian form for n: one (1 статья), few (2 статьи),
// many (5 статей).
func RuPlural(n int, one, few, many string) string {
	n10, n100 := n%10, n%100
	switch {
	case n10 == 1 && n100 != 11:
		return one
	case n10 >= 2 && n10 <= 4 && (n100 < 12 || n100 > 14):
		return few
	}
	return many
}
