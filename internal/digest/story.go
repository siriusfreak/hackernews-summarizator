package digest

// The deep dive into ONE story ("Разбор и подкаст"). It is the daily
// digest's pipeline pointed at a single story: outline → sections, each with
// its own web search → intro → outro, the same house rules, the same
// grounding check and the same plain-text shape, so the site renders it and
// the podcast worker splits it without knowing which kind it got. What
// differs is the material: instead of 25 one-paragraph summaries it is one
// story in depth — its stored summary plus the article and the Hacker News
// discussion fetched again at the time of the request.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/store"
	"hackernews-summarizator/internal/textguard"
	"hackernews-summarizator/internal/tglink"
)

// Material budget per page, in runes. It is the budget the summarizer's
// fetch keeps (15 000), counted in runes rather than bytes so a Cyrillic
// page is not cut mid-letter. Every section call and its grounding check
// carry the whole material, so it also bounds their size: ~35k runes
// (≈10k tokens) with the summary and the search results, ~45k with two
// pages the summary cites at their smaller budget.
const (
	articleMaxRunes    = 15000
	discussionMaxRunes = 15000
	relatedMaxRunes    = 5000
	// maxRelatedFetched: the summary cites two or three pages; the first
	// two are the primary sources (the researcher's own write-up, the
	// lab's incident report) often enough to be worth a fetch each.
	maxRelatedFetched = 2
	// repoMaxRunes is a repository's dossier (github.Dossier), which the
	// GitHub reader already keeps near 25 000 runes: its README, docs and
	// issues are the whole of what a deep dive into a repository has, where
	// an article story has the article and its discussion.
	repoMaxRunes = 26000
)

// angleDiscussion is the outline's angle of the section on what the Hacker
// News discussion argues (the others are "facts" and "context").
const angleDiscussion = "discussion"

// storyGenre is the wording of a deep dive. The house rules around it are
// the daily digest's (see genre).
var storyGenre = genre{
	kind:  "long-form deep dive into one tech story",
	craft: "Stay on this section's angle: the other angles have sections of their own. Go deep, not wide.",
	// The discussion section's line; the others are told to leave the
	// discussion to it (discussionRule). "As their authors argued it": the
	// daily line alone asked for "the strongest version", and the 49883471
	// run strengthened a commenter's side with an analogy he never used.
	disagree: "Where the community disagreed, present the strongest version of both sides as their authors argued it.",
	// A deep dive may be requested days after the story, so "the last 24
	// hours" no longer holds; relative dates in a page fetched today would
	// otherwise be turned into wrong calendar dates.
	dateRule: "Do not date events unless the material states the date. Never turn a relative date in the " +
		"material (\"2 hours ago\", «вчера», «в прошлом месяце») into a calendar date.",
	// A deep dive's discussion section is built from what named people
	// argue, and the 49883471 run put a compiler analogy in a commenter's
	// mouth and subpoenas, oaths and document requests in Newport's; the
	// podcast then quoted them. The check (checkAttributions) catches what
	// this rule does not prevent.
	attributionRule: "\n- When you present what a named commenter or the article's author argues, use only the arguments,\n" +
		"  analogies, examples and proposals they actually wrote. You may strengthen a side, but whatever you add\n" +
		"  is yours: mark it («можно добавить», «продолжая эту мысль») and never phrase it as theirs. Do not add\n" +
		"  procedural or concrete details (subpoenas, oaths, document requests) to a proposal the material\n" +
		"  states in general terms.",
	checkAttributions: true,
	materialHeading:   "Material about the story (its summary, the article itself, the pages the summary cites and the discussion):",
	expandHint:        "what the discussion adds to the article or disputes in it",
	// Not "say what the story is": the intro then retold the facts. In the
	// 49884363 E2E its December 2025 / 335 000 devices / Raven / Wing / 911
	// came back in section 1 and in podcast lines 3, 18 and 22 (the opening
	// draws on the intro alone), and its first two sentences — the reply's
	// teaser — retold the channel post the reply sits under. Its second
	// paragraph described the article's structure. With this brief, 6 of 6
	// live runs had no digits and no description of the sections.
	introBrief: "Open with the question this story raises and why it deserves a close look, not with a retelling " +
		"of its facts: no figures, dates or counts (the sections give them, and the opening would only repeat them). " +
		"Do not say what the sections do or how the article is organised.",
	// Whole sections (one runs ~2 500 runes). Every section of a deep dive
	// draws on the same material, so a later one repeats whatever it cannot
	// see: with the daily digest's 900 runes, the 49883471 run retold in its
	// third section the air-gap exchange that closed the second.
	recapRunes: 4000,
}

// RunStory writes, stores and announces the deep dive into the story s. The
// digest is stored with Kind DigestStory and the slug StorySlug(source, id),
// so the podcast worker picks it up like any digest. It is announced as a
// reply to the story's channel post when s.TelegramMsgID is known (the reply
// id is stored: the podcast replies to it), and not at all otherwise: the
// site has it, and the podcast worker keeps it site-only too.
//
// A story whose deep dive is already stored (a crash between saving it and
// recording the request as done) gets an error wrapping
// store.ErrStoryDigestExists before any model is called; the caller finishes
// the request with the stored digest (StoryResearchDigest).
//
// Once the digest is saved RunStory succeeds: a failed announcement is
// logged, not returned. The article is readable and the research worker
// turns the post's button into a link to it; an error would only make the
// worker pay for the whole research again and then fail on the stored slug.
// The OnPublished hooks run after the announcement, whatever its outcome.
//
// The announcement and its stored id run on a context detached from ctx
// (bounded by postSaveTimeout): ctx is the research job's, which a SIGTERM or
// the job deadline cancels, and nothing recovers an announcement cut short
// after the save — the worker's retry finds the stored digest and finishes
// without announcing. A reply aborted by the cancel left the user with no
// answer under the post and the episode site-only; one posted but with its id
// lost promised a podcast that never came.
func (g *Generator) RunStory(ctx context.Context, s domain.Summary) (domain.Digest, error) {
	if strings.TrimSpace(s.SourceName) == "" || strings.TrimSpace(s.StoryID) == "" {
		return domain.Digest{}, fmt.Errorf("story research: story has no source or id")
	}
	slug := StorySlug(s.SourceName, s.StoryID)
	log := g.logger.With("story", s.SourceName+":"+s.StoryID, "slug", slug)

	// Checked before any model call: the slug is the story's, so a stored
	// one means this research already ran.
	taken, err := g.store.SlugTaken(ctx, slug)
	if err != nil {
		return domain.Digest{}, fmt.Errorf("story research: slug: %w", err)
	}
	if taken {
		return domain.Digest{}, fmt.Errorf("story research %s: %w", slug, store.ErrStoryDigestExists)
	}

	started := time.Now()
	pages := g.fetchStory(ctx, s)
	if strings.TrimSpace(s.Text) == "" && pages.article == "" && pages.discussion == "" {
		return domain.Digest{}, fmt.Errorf("story research %s: no material (no summary, nothing fetched)", slug)
	}
	material := storyMaterial(s, pages)
	log.Info("digest: story research: building", "title", s.Title, "article_runes", runeLen(pages.article),
		"discussion_runes", runeLen(pages.discussion), "summary_runes", runeLen(s.Text), "related_pages", len(pages.related),
		"repo", pages.repo)

	ol, err := g.buildStoryOutline(ctx, s, pages, material)
	if err != nil {
		return domain.Digest{}, fmt.Errorf("story research %s: outline: %w", slug, err)
	}
	// Before anything is written: every section, the intro and the outro
	// are shown the title, and it is the reply's bold line, the podcast's
	// caption and the site's H1.
	ol.Title = g.groundTitle(ctx, ol.Title, material)
	log.Info("digest: story outline ready", "title", ol.Title, "sections", len(ol.Sections))

	var found []tavily.SearchResult
	art, err := g.writeArticle(ctx, storyGenre, ol, func(sec outlineSection, recaps []string) (string, error) {
		results := g.search(ctx, sec.Query)
		gen := storyGenre
		gen.craft += otherAngles(ol, sec)
		gen.disagree = discussionRule(ol, sec)
		if !hasDiscussion(s) {
			gen.disagree = noDiscussionRule
		}
		text, err := g.composeSection(ctx, gen, ol, sec, material, numberedResearch(results), recaps)
		if err != nil {
			return "", err
		}
		found = append(found, g.usedResults(ctx, sec, text, material, results)...)
		return text, nil
	})
	if err != nil {
		return domain.Digest{}, fmt.Errorf("story research %s: %w", slug, err)
	}

	now := time.Now()
	start := s.GeneratedAt
	if start.IsZero() || start.After(now) {
		start = now
	}
	d := domain.Digest{
		Slug:    slug,
		Title:   ol.Title,
		Article: art.text,
		URL:     g.siteURL("/digests/" + slug),
		Sources: storySources(s, found),
		// From the story's arrival in the feed to the research: the window
		// the material covers.
		PeriodStart:     start,
		PeriodEnd:       now,
		Kind:            domain.DigestStory,
		StorySource:     s.SourceName,
		StoryExternalID: s.StoryID,
	}
	id, err := g.store.SaveDigest(ctx, d)
	if err != nil {
		return domain.Digest{}, fmt.Errorf("story research %s: save digest: %w", slug, err)
	}
	d.ID = id
	log.Info("digest: story research saved", "id", id, "url", d.URL, "words", len(strings.Fields(d.Article)),
		"sections", art.sections, "sources", len(d.Sources), "elapsed", time.Since(started).Round(time.Second).String())
	// Deferred so the hooks run after the announcement id is stored (the
	// podcast replies to it) and still run when announcing fails.
	defer g.firePublished()
	// The digest is committed: see the doc comment for why the rest must not
	// be cut short by the job's cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postSaveTimeout)
	defer cancel()

	if s.TelegramMsgID == 0 {
		log.Info("digest: story has no known channel post; the deep dive stays on the site")
		return d, nil
	}
	msgID, err := g.telegram.AnnounceReply(ctx, s.TelegramMsgID,
		storyAnnouncement(d.URL, d.Title, shortSummary(art.intro), g.ivRHash, len(g.onPublished) > 0))
	if err != nil {
		log.Error("digest: story research stored but its announcement failed", "url", d.URL,
			"reply_to", s.TelegramMsgID, "err", err)
		return d, nil
	}
	d.AnnounceMessageID = msgID
	// Losing the id only means the podcast goes out without a reply target
	// (site only), so it must not fail the research.
	if err := g.store.SetDigestAnnouncement(ctx, id, msgID); err != nil {
		log.Warn("digest: could not store the story announcement id", "err", err, "digest_id", id, "message_id", msgID)
	}
	log.Info("digest: story research announced", "url", d.URL, "reply_to", s.TelegramMsgID, "message_id", msgID)
	return d, nil
}

// otherAngles names the sections other than sec, for sec's craft line. The
// recaps show a section what came before it, not what comes after: in the
// 49883471 run the first section ("what happened") also retold the
// discussion's arguments, which the second section then told again.
func otherAngles(ol outline, sec outlineSection) string {
	var others []string
	for _, o := range ol.Sections {
		if o.Heading != sec.Heading {
			others = append(others, fmt.Sprintf("«%s» (%s)", o.Heading, strings.TrimSpace(o.Focus)))
		}
	}
	if len(others) == 0 {
		return ""
	}
	return " The other sections cover the rest; leave it to them: " + strings.Join(others, "; ") + "."
}

// discussionRule is the disagreement line of sec's prompt. Only the
// discussion section presents the two sides; the others are told to leave
// the thread to it. With the daily digest's line in every section, 3 of 4
// runs of 49883471 closed section 1 by walking through the same four
// commenters section 2 was built on; with this rule, 2 of 2 runs kept the
// discussion in its section. Without a section marked "discussion" (an
// outline that dropped the angle, or did not say) every section keeps the
// line.
func discussionRule(ol outline, sec outlineSection) string {
	isDiscussion := func(s outlineSection) bool {
		return strings.EqualFold(strings.TrimSpace(s.Angle), angleDiscussion)
	}
	for _, o := range ol.Sections {
		if !isDiscussion(o) {
			continue
		}
		if isDiscussion(sec) {
			return storyGenre.disagree
		}
		return fmt.Sprintf("Do not retell the Hacker News discussion or name its commenters; that is «%s»'s job. "+
			"Use the article and the research.", o.Heading)
	}
	return storyGenre.disagree
}

// StorySlug is the public URL segment of a story's deep dive,
// "story-<source>-<id>" (story-hackernews-49883471). Anything outside
// [a-z0-9-] becomes a dash, so the slug is always a safe path segment and
// the podcast's file name derived from it passes the site's check.
func StorySlug(source, externalID string) string {
	b := []byte(strings.ToLower("story-" + source + "-" + externalID))
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

// storyAnnouncement is the reply under the story's channel post (HTML). The
// invisible preview anchor comes first, as in the daily announcement, so the
// reply carries the Instant View card of the article. The podcast line is
// only promised when a hook is registered: the podcast worker's Notify is
// the one hook, registered only when the podcast is enabled.
//
// The label sits on a line of its own, above the bold title: the titles the
// outline writes carry a colon of their own (both live ones did), and
// «Разбор: Сеть Flock видна целиком: как…» read as two labels in a row.
func storyAnnouncement(url, title, teaser, ivRHash string, podcast bool) string {
	var b strings.Builder
	b.WriteString(tglink.PreviewAnchor(url, ivRHash))
	b.WriteString("📖 Разбор\n<b>" + escapeHTML(title) + "</b>\n\n")
	if teaser = strings.TrimSpace(teaser); teaser != "" {
		b.WriteString(escapeHTML(teaser) + "\n\n")
	}
	b.WriteString(`<a href="` + escapeHTML(url) + `">Читать разбор →</a>`)
	if podcast {
		b.WriteString("\nПодкаст будет здесь через несколько минут.")
	}
	return b.String()
}

// buildStoryOutline plans the deep dive. Beyond the angles, its rules carry
// what the live runs got wrong:
//   - "angle" names the discussion section, so the others can be told to
//     leave the thread to it (discussionRule);
//   - a query must name something concrete: "background the material does
//     NOT contain" produced concept queries («hardcoded secrets», «privacy
//     vs transparency», even for the discussion angle) that found tutorials,
//     policy overviews and a personal Facebook post, all listed as sources;
//   - a number in the title must be the material's, for the same thing: the
//     49884363 title said «открыл 300 000 камер» where the material has
//     ~300 000 devices (170 000 of them cameras). groundTitle checks it.
func (g *Generator) buildStoryOutline(ctx context.Context, s domain.Summary, pages storyPages, material string) (outline, error) {
	prompt := fmt.Sprintf(`You are the editor of a %s-language tech channel, planning a long-form deep dive into ONE story
that readers asked to have taken apart.

Below are the story, its summary, the article itself, the pages the summary cites and the Hacker News discussion.
Plan exactly %d sections. Each section is one ANGLE on this story. The usual three are:
1. "facts": what happened and how it works — the facts, the mechanism, what is actually new;
2. "discussion": what the discussion argues — the strongest version of each side, as its authors argued it;
3. "context": prior art, alternatives, what it changes and for whom.
Adapt them to the story; drop an angle the material cannot fill rather than padding it.
%s
Rules:
- Every section must have a clear angle, not just a topic label, and the sections must not overlap.
- "angle" says which of the three the section takes: "facts", "discussion" or "context"%s.
- "query" is a web-search query (English) for background beyond the material below. It must name something
  concrete: this story's company, product, person or incident, or a named earlier incident, law, project or
  product it connects to. Never a bare concept ("hardcoded secrets", "privacy vs transparency"): those find
  tutorials and opinion posts, not background.
- Headings and title in %s. The title must be catchy and specific to this story — not "Разбор истории",
  and not a translation of the original headline.
- The title may contain a number, date or name only if the material states it for the same thing (same noun,
  unit and scope): never turn devices into cameras, never round a count up or add "more than". If unsure,
  leave the number out.

Respond with ONLY valid JSON, no other text:
{"title":"...","lead":"one-sentence hook in %s","sections":[{"heading":"...","angle":"facts","focus":"what this section argues, 1-2 sentences","query":"..."}]}

%s`, g.language, targetSections, outlineHints(s, pages), evidenceAngle(s), g.language, g.language, material)

	raw, err := g.complete(ctx, prompt)
	if err != nil {
		return outline{}, err
	}
	ol, err := parseOutline(raw, s.Title)
	if err != nil {
		return outline{}, err
	}
	// The length budget (~1500 words) is sized for three sections; a fourth
	// would push the article past it and thin every section out.
	if len(ol.Sections) > targetSections {
		ol.Sections = ol.Sections[:targetSections]
	}
	return ol, nil
}

// outlineHints adapts the usual angles to a story that is a GitHub
// repository, or has no discussion (a link summarized on demand). The
// Strata repository's summary retold its README's figures as facts, one of
// them wrong; a deep dive must weigh them against what the repository shows.
func outlineHints(s domain.Summary, p storyPages) string {
	var b strings.Builder
	if p.repo != "" {
		b.WriteString(`
The story is a GitHub repository (` + p.repo + `), and the material has its dossier: the record, README, docs,
releases, commits, most discussed issues and file tree. Take the repository apart rather than retell its README:
how it actually works (from the docs and the code layout: what it is built on, what is new), which headline claims
the repository backs with benchmark files, tests or measurements and which are only the README's, and how mature it
is (age, release cadence, contributors and how much is one person's work, license, what the issues say breaks).
`)
	}
	if !hasDiscussion(s) {
		b.WriteString(`
This story was not posted to Hacker News: there is no discussion to report, so plan no "discussion" section.
Take an "evidence" angle in its place: what backs the story's claims, what contradicts them and what is still
unproven.
`)
	}
	return b.String()
}

// evidenceAngle adds the "evidence" angle to the outline's list for a story
// with no discussion.
func evidenceAngle(s domain.Summary) string {
	if hasDiscussion(s) {
		return ""
	}
	return `, or "evidence" in place of "discussion"`
}

// noDiscussionRule replaces the disagreement line of a deep dive into a
// story with no discussion: told to present "both sides as their authors
// argued it", a section would have to invent the authors.
const noDiscussionRule = "There is no discussion of this story: never attribute views to commenters, «сообщество» or users the material does not quote."

// hasDiscussion reports whether the story has a discussion of its own: a
// feed story does, a link summarized on demand does not.
func hasDiscussion(s domain.Summary) bool { return strings.TrimSpace(s.DiscussURL) != "" }

// storyPages is what a fresh fetch found, as plain text: "" for a page that
// could not be fetched.
type storyPages struct {
	article    string
	discussion string
	related    []relatedPage // pages the summary cites, those that came back
	// repo is "owner/name" when article is a GitHub repository's dossier.
	repo string
}

type relatedPage struct {
	title, url, text string
}

// fetchStory fetches the article, the discussion and the first pages the
// summary cites (summaryLinks) again. The stored summary is a paragraph
// written for the feed; a deep dive needs the source, the whole argument and
// the primary sources: without them the 49884363 run's «how it works»
// section only reworded the summary's bullets, although the researcher's own
// technical write-up was one of its links. A failure is not fatal: the
// summary alone still makes a (thinner) article.
//
// Results are matched to the pages by URL (Tavily returns the URL asked
// for), so a cited page never becomes "the article" when the article itself
// failed.
func (g *Generator) fetchStory(ctx context.Context, s domain.Summary) storyPages {
	var p storyPages
	articleURL := s.ArticleURL
	if sameURL(articleURL, s.DiscussURL) {
		articleURL = "" // an Ask HN post: the page is the discussion
	}
	// A repository is read as one, as the summary was (github.Fetcher): its
	// page is GitHub's navigation around a README cut short.
	if g.repos != nil && articleURL != "" {
		d, ok, err := g.repos.DossierFor(ctx, articleURL)
		switch {
		case err != nil:
			g.logger.Warn("digest: could not read the repository; fetching its page instead", "story", s.StoryID,
				"url", articleURL, "err", err)
		case ok:
			p.article, p.repo = truncate(d.Text, repoMaxRunes), d.Repo
			articleURL = ""
		}
	}
	if g.web == nil {
		return p
	}
	var urls []string
	if articleURL != "" {
		urls = append(urls, articleURL)
	}
	if s.DiscussURL != "" {
		urls = append(urls, s.DiscussURL)
	}
	var related []domain.RelatedLink
	for _, l := range summaryLinks(s.Text) {
		if len(related) == maxRelatedFetched {
			break
		}
		if sameURL(l.URL, s.ArticleURL) || sameURL(l.URL, s.DiscussURL) {
			continue
		}
		related = append(related, l)
		urls = append(urls, l.URL)
	}
	if len(urls) == 0 {
		return p
	}
	results, err := g.web.Extract(ctx, urls)
	if err != nil {
		g.logger.Warn("digest: story fetch failed; writing from the stored summary", "story", s.StoryID, "err", err)
		return p
	}
	var unmatched []string
	for _, r := range results {
		switch {
		case s.DiscussURL != "" && sameURL(r.URL, s.DiscussURL):
			text, n := hnComments(r.RawContent, hnItemID(s.DiscussURL))
			if n == 0 { // not an HN thread, or its layout changed
				text = cleanPage(r.RawContent)
			}
			p.discussion = truncate(text, discussionMaxRunes)
		case articleURL != "" && sameURL(r.URL, articleURL):
			p.article = truncate(cleanPage(r.RawContent), articleMaxRunes)
		default:
			matched := false
			for _, l := range related {
				if sameURL(r.URL, l.URL) {
					if text := strings.TrimSpace(cleanPage(r.RawContent)); text != "" {
						p.related = append(p.related, relatedPage{title: l.Title, url: l.URL, text: truncate(text, relatedMaxRunes)})
					}
					matched = true
					break
				}
			}
			if !matched {
				unmatched = append(unmatched, r.URL)
				// With the article and the discussion alone asked for, a
				// result under another URL can only be the article.
				if len(related) == 0 && articleURL != "" && p.article == "" {
					p.article = truncate(cleanPage(r.RawContent), articleMaxRunes)
				}
			}
		}
	}
	if len(unmatched) > 0 {
		g.logger.Info("digest: story fetch returned pages under other URLs", "story", s.StoryID, "urls", unmatched)
	}
	return p
}

// storyMaterial is everything a section of the deep dive may use, besides
// its own web search.
func storyMaterial(s domain.Summary, p storyPages) string {
	orNone := func(text string) string {
		if strings.TrimSpace(text) == "" {
			return "(could not be fetched)"
		}
		return text
	}
	var b strings.Builder
	if hasDiscussion(s) {
		fmt.Fprintf(&b, "### %s (%d баллов, %d комментариев)\nURL: %s\nОбсуждение: %s\n\n",
			s.Title, s.Score, s.NumComments, s.ArticleURL, s.DiscussURL)
	} else {
		// A link summarized on demand: no score, no comments, no thread.
		// "0 баллов, 0 комментариев" and an empty thread would read as a story
		// nobody cared about.
		fmt.Fprintf(&b, "### %s\nURL: %s\n(sent to the channel directly, not posted to Hacker News: there is no discussion)\n\n",
			s.Title, s.ArticleURL)
	}
	fmt.Fprintf(&b, "SUMMARY (written when the story was published):\n%s\n\n", strings.TrimSpace(s.Text))
	if p.repo != "" {
		fmt.Fprintf(&b, "THE REPOSITORY (read from the GitHub API now: its record, README, docs, releases, commits, "+
			"issues and file tree; may be cut off):\n%s\n\n", p.article)
	} else {
		fmt.Fprintf(&b, "THE ARTICLE (fetched now; may be cut off):\n%s\n\n", orNone(p.article))
	}
	if len(p.related) > 0 {
		b.WriteString("RELATED SOURCES (pages the summary cites; fetched now; may be cut off):\n")
		for _, r := range p.related {
			fmt.Fprintf(&b, "#### %s (%s)\n%s\n\n", r.title, r.url, r.text)
		}
	}
	if hasDiscussion(s) {
		fmt.Fprintf(&b, "THE HACKER NEWS DISCUSSION (fetched now, top of the thread first; may be cut off; "+
			"a line starting with \"name:\" begins that commenter's comment):\n%s\n", orNone(p.discussion))
	}
	return b.String()
}

// storySources lists what the deep dive was written from, for the site's
// "Источники": the article, the discussion, the links the summary cites (its
// «Ссылки по теме» block — the primary sources, which the E2E articles
// relied on and did not list) and the web search results the sections drew
// on (found; see usedResults). Duplicates are dropped.
func storySources(s domain.Summary, found []tavily.SearchResult) []domain.RelatedLink {
	var out []domain.RelatedLink
	seen := map[string]bool{}
	add := func(title, link string) {
		title, link = strings.TrimSpace(title), strings.TrimSpace(link)
		if title == "" || link == "" || seen[normURL(link)] {
			return
		}
		seen[normURL(link)] = true
		out = append(out, domain.RelatedLink{Title: title, URL: link})
	}
	add(s.Title, s.ArticleURL)
	add("Обсуждение на Hacker News", s.DiscussURL)
	for _, l := range summaryLinks(s.Text) {
		add(l.Title, l.URL)
	}
	for _, l := range s.RelatedLinks {
		add(l.Title, l.URL)
	}
	for _, r := range found {
		add(r.Title, r.URL)
	}
	return out
}

// sameURL reports whether a and b address the same page, ignoring the
// scheme, a "www." prefix, a default port, a trailing slash and a fragment:
// Tavily hands URLs back normalised, and on the 49883471 run it returned the
// same mondaq.com article with and without ":443".
func sameURL(a, b string) bool {
	return a != "" && b != "" && normURL(a) == normURL(b)
}

func normURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(raw)
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		host += ":" + p
	}
	return host + strings.TrimRight(u.EscapedPath(), "/") + "?" + u.RawQuery
}

// Page cleaning. Tavily returns pages as markdown with every link, image and
// table cell kept: the discussion of the 47-comment story 49883471 came back
// as 101 173 characters, most of them HN's vote, reply and navigation links
// wrapped in table pipes, and HN's nested tables rendered two and three
// times over. Left in, they would fill the budget with navigation and
// repeats and push most of the comments out.
var (
	pageImageRe = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	// HN's collapse toggle, whose URL itself holds parentheses.
	hnToggleRe = regexp.MustCompile(`\[\[[–+-]\]\]\(javascript:void\(0\)\)`)
	// HN's comment head: "[name](user?id=name) [1 hour ago](item?id=N)".
	hnCommentHeadRe = regexp.MustCompile(`\[([^\]]+)\]\(user\?id=[^)]*\)\s*\[[^\]]*\]\(item\?id=\d+\)`)
	// HN's per-comment and page navigation links.
	hnControlRe = regexp.MustCompile(`\[(?:reply|parent|next|prev|root|context|hide|past|favorite|flag|vouch|edit|delete|help|login|new|comments|threads|submit|web)\]\([^)]*\)`)
	hnAngleRe   = regexp.MustCompile(`<(?:ask|show|jobs|submit)>`)
	pageLinkRe  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	tableRuleRe = regexp.MustCompile(`\|?(?:\s*-{3,}\s*\|)+`)
	spacesRe    = regexp.MustCompile(`[ \t\x{a0}]+`)
	blankRunsRe = regexp.MustCompile(`\n{3,}`)
)

// hnComments extracts the comments of an HN item page from Tavily's
// markdown: one "name: text" paragraph per comment, "name (to parent): text"
// for a reply, in page order (top threads first), each comment once however
// often the page repeats it. storyID is the page's own item id, whose head
// ("154 points by name 2 hours ago") is not a comment. n is the number of
// comments found; 0 means the page is not in the layout this parser knows,
// and the caller falls back to cleanPage.
//
// On 49883471 the 101 173-character page became 47 comments in ~24 000
// runes; cleaning alone left 59 667 runes with most comments repeated.
func hnComments(md, storyID string) (text string, n int) {
	heads := hnHeadRe.FindAllStringSubmatchIndex(md, -1)
	names := map[string]string{} // item id → author, for "(to parent)"
	var b strings.Builder
	for i, h := range heads {
		name, id := md[h[2]:h[3]], md[h[4]:h[5]]
		if id == storyID || names[id] != "" {
			continue
		}
		names[id] = name
		end := len(md)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		body := md[h[1]:end]
		// A comment ends at its reply link; what follows is the next row's
		// table cells or, after the last one, the page footer.
		if j := strings.Index(body, "[reply]("); j >= 0 {
			body = body[:j]
		}
		parent := ""
		if m := hnParentRe.FindStringSubmatch(body); m != nil {
			parent = names[m[1]]
		}
		body = strings.Join(strings.Fields(cleanPage(body)), " ")
		if body == "" || body == "[flagged]" || body == "[dead]" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		if parent != "" {
			fmt.Fprintf(&b, "%s (to %s): %s", name, parent, body)
		} else {
			fmt.Fprintf(&b, "%s: %s", name, body)
		}
		n++
	}
	return b.String(), n
}

var (
	// hnHeadRe is a comment's (or the story's) head row:
	// "[name](user?id=name) [1 hour ago](item?id=N)".
	hnHeadRe = regexp.MustCompile(`\[([^\]]+)\]\(user\?id=[^)]*\)\s*\[[^\]]*\]\(item\?id=(\d+)\)`)
	// hnParentRe is a reply's link to the comment it answers.
	hnParentRe = regexp.MustCompile(`\[parent\]\(#(\d+)\)`)
	// "[[2 more]](javascript:void(0))" on a collapsed thread.
	hnMoreRe = regexp.MustCompile(`\[\[\d+ more\]\]\(javascript:void\(0\)\)`)
)

// hnItemID is the id query parameter of an HN item URL; "" otherwise.
func hnItemID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Query().Get("id")
}

// cleanPage turns Tavily's markdown into plain text: images, HN's controls
// and table rules go, a link keeps its text, and each HN comment starts a
// paragraph with "name:". Text it does not recognise passes through.
func cleanPage(md string) string {
	s := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(md)
	s = pageImageRe.ReplaceAllString(s, "")
	s = hnToggleRe.ReplaceAllString(s, "")
	s = hnMoreRe.ReplaceAllString(s, "")
	s = hnCommentHeadRe.ReplaceAllString(s, "\n\n$1:")
	s = hnControlRe.ReplaceAllString(s, "")
	s = hnAngleRe.ReplaceAllString(s, "")
	s = pageLinkRe.ReplaceAllString(s, "$1")
	s = tableRuleRe.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "|", " ")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spacesRe.ReplaceAllString(l, " "))
	}
	s = blankRunsRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	return strings.TrimSpace(s)
}

func runeLen(s string) int { return len([]rune(s)) }

// summaryLinks reads the «Ссылки по теме:» block the summarizer ends a
// summary with ("- Title: URL" per line; summarizer/agent/agent.go). The
// links are not stored anywhere else: Summary.RelatedLinks is never filled
// from the database, so a deep dive listed none of the pages the summary
// cited. Titles may hold colons of their own ("METR: Hugging Face incident
// investigation report: https://…"), so the title is what precedes the URL.
// The block ends at the first blank line after a link or at «Теги:».
func summaryLinks(text string) []domain.RelatedLink {
	var out []domain.RelatedLink
	in := false
	for _, line := range strings.Split(text, "\n") {
		l := strings.TrimSpace(line)
		if !in {
			rest, ok := strings.CutPrefix(l, "Ссылки по теме")
			if !ok {
				continue
			}
			in = true
			l = strings.TrimSpace(strings.TrimLeft(rest, ":"))
			if l == "" {
				continue
			}
		}
		if l == "" {
			if len(out) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(l, "Теги:") {
			break
		}
		for _, p := range []string{"- ", "* ", "• ", "– "} {
			if rest, ok := strings.CutPrefix(l, p); ok {
				l = strings.TrimSpace(rest)
				break
			}
		}
		loc := summaryURLRe.FindStringIndex(l)
		if loc == nil {
			continue
		}
		link := strings.TrimRight(l[loc[0]:loc[1]], `.,;:!?)»"'`)
		title := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(l[:loc[0]]), ":—–- "))
		if title == "" {
			if u, err := url.Parse(link); err == nil && u.Host != "" {
				title = strings.TrimPrefix(u.Hostname(), "www.")
			} else {
				title = link
			}
		}
		out = append(out, domain.RelatedLink{Title: title, URL: link})
	}
	return out
}

// summaryURLRe is a bare link in the summary text (as web/meta.go's urlRe).
var summaryURLRe = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `]+`)

// titleCheckPrompt is the title's own fact check. The section check's
// wording ("not the same fact in different units or rounding") let the judge
// accept devices as cameras: fed the 49884363 title as a "section", it
// flagged «300 000 камер» 2 times in 4; this prompt flagged it 4 in 4 and
// nothing in 5 runs over two correct titles.
const titleCheckPrompt = `You are fact-checking the TITLE of an article against the ONLY material its author was given.

A number, date, count or name in the title is supported only when the material states it for the SAME noun,
unit and scope: "300 000 devices" does not support "300 000 cameras", and "about 300 000" does not support
"more than 300 000". Ignore wording, framing and tone: a catchy phrase is not a claim.

Respond with ONLY valid JSON, no other text:
{"unsupported": ["exact fragment of the title", "..."]}
An empty list means the title checks out.

MATERIAL:
%s

TITLE:
%s`

// groundTitle fact-checks the outline's title and, when the judge flags a
// specific in it, asks the writer for a title without it. The title is the
// most visible string of a deep dive — the reply's bold line, the podcast's
// caption and audio title, the site's H1 — and nothing else checks it. A
// rewrite is kept only when it is one line, has no foreign script, no longer
// carries a flagged fragment and has no number the material lacks;
// otherwise, and when a call fails, the title stays (logged). Digits are not
// stripped mechanically: «открыл камер» is worse than the flagged title.
func (g *Generator) groundTitle(ctx context.Context, title, material string) string {
	if g.judge == nil || strings.TrimSpace(title) == "" {
		return title
	}
	raw, err := g.completeWith(ctx, g.judge, fmt.Sprintf(titleCheckPrompt, material, title))
	if err != nil {
		g.logger.Warn("digest: title check failed, keeping the title", "title", title, "err", err)
		return title
	}
	var parsed struct {
		Unsupported []string `json:"unsupported"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		extracted, ok := extractJSON(raw)
		if !ok || json.Unmarshal([]byte(extracted), &parsed) != nil {
			g.logger.Warn("digest: title check unparsable, keeping the title", "title", title)
			return title
		}
	}
	var flags []string
	for _, f := range parsed.Unsupported {
		if f = strings.TrimSpace(f); f != "" {
			flags = append(flags, f)
		}
	}
	if len(flags) == 0 {
		return title
	}

	var list strings.Builder
	for _, f := range flags {
		list.WriteString("- " + f + "\n")
	}
	fixed, err := g.complete(ctx, fmt.Sprintf(`A fact-checker could not find these specifics of an article's title in the material it was written from:
%s
Title: %s

Write a new title in %s without them: catchy and specific to the story, one line, and no number that is not
in the old title. If a specific cannot be said correctly, leave it out rather than guess. Respond with the
title only.`, list.String(), title, g.language))
	if err != nil {
		g.logger.Warn("digest: title rewrite failed, keeping the flagged title", "title", title, "flags", flags, "err", err)
		return title
	}
	fixed = strings.Trim(strings.TrimSpace(fixed), `«»"“”`)
	fixed = strings.TrimSpace(fixed)
	reason := ""
	switch {
	case fixed == "" || strings.Contains(fixed, "\n"):
		reason = "not one line"
	case textguard.HasForeignScript(fixed):
		reason = "foreign script"
	default:
		for _, f := range flags {
			if containsClaim(fixed, f) {
				reason = "still carries " + f
				break
			}
		}
		if reason == "" {
			if n := numberMissingFrom(fixed, material); n != "" {
				reason = "number " + n + " is not in the material"
			}
		}
	}
	if reason != "" {
		g.logger.Warn("digest: title rewrite unusable, keeping the flagged title", "title", title, "flags", flags,
			"rewrite", fixed, "reason", reason)
		return title
	}
	g.logger.Info("digest: title corrected", "was", title, "flags", flags, "title", fixed)
	return fixed
}

// numberRe is a number as a title or a page writes it: "300 000", "300,000",
// "3.5", "2025".
var numberRe = regexp.MustCompile(`\d(?:[\d\x{a0}\x{202f} ,.]*\d)?`)

// numberMissingFrom returns the first number of text that material does not
// have ("" when all are there), comparing digits only, so "300 000",
// "300,000" and "300000" are one number.
func numberMissingFrom(text, material string) string {
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	have := map[string]bool{}
	for _, n := range numberRe.FindAllString(material, -1) {
		have[digits(n)] = true
	}
	for _, n := range numberRe.FindAllString(text, -1) {
		if !have[digits(n)] {
			return n
		}
	}
	return ""
}

// usedResultsPrompt asks which search results a section drew on.
const usedResultsPrompt = `You are checking which web search results a section of an article actually drew on.

The author was given the STORY MATERIAL and the numbered SEARCH RESULTS below. List the numbers of the results
the SECTION takes a fact, figure, name, quote or argument from that the story material does not contain. A
result the section merely agrees with, or whose point the story material already makes, was not used.

Respond with ONLY valid JSON, no other text:
{"used": [1, 3]}
An empty list means the section used none of them.

STORY MATERIAL:
%s

SEARCH RESULTS:
%s

SECTION:
%s`

// usedResults returns the search results the written section drew on, for
// «Источники». Every result a section was given used to be listed: the
// 49884363 E2E listed 12 search hits (Sourcery, Codacy, Snyk Learn, NCSL, a
// personal Facebook post…) although every specific in its sections came from
// the summary and the thread. Matching the Russian text against result
// titles and figures is unreliable both ways («API» matches half the hits,
// «Института будущего жизни» matches none), so the judge decides. Without a
// judge, or when it fails, none is listed, as the daily digest lists none.
func (g *Generator) usedResults(ctx context.Context, sec outlineSection, text, material string, results []tavily.SearchResult) []tavily.SearchResult {
	if g.judge == nil || len(results) == 0 {
		return nil
	}
	raw, err := g.completeWith(ctx, g.judge, fmt.Sprintf(usedResultsPrompt, material, numberedResearch(results), text))
	if err != nil {
		g.logger.Warn("digest: could not tell which search results a section used; listing none", "heading", sec.Heading, "err", err)
		return nil
	}
	var parsed struct {
		Used []int `json:"used"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		extracted, ok := extractJSON(raw)
		if !ok || json.Unmarshal([]byte(extracted), &parsed) != nil {
			g.logger.Warn("digest: used-results answer unparsable; listing none", "heading", sec.Heading)
			return nil
		}
	}
	used := map[int]bool{}
	for _, n := range parsed.Used {
		used[n] = true
	}
	var out []tavily.SearchResult
	for i, r := range results {
		if used[i+1] {
			out = append(out, r)
		}
	}
	g.logger.Info("digest: search results a section drew on", "heading", sec.Heading, "used", len(out), "given", len(results))
	return out
}
