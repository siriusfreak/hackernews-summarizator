// Package digest builds a daily long-form article from the summaries published
// over the last 24 hours and posts it to telegra.ph.
//
// The pipeline follows the standard deep-research shape: decompose the day's
// material into an outline, then write each section separately with its own
// retrieval step, then assemble. Generating ~4000 words in one call produces
// shallow, truncated text — section-by-section keeps each call small enough to
// stay dense while the outline keeps the whole coherent.
package digest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/store"
	"hackernews-summarizator/internal/textguard"
	"hackernews-summarizator/internal/tglink"
)

// Target length. The article must fit ONE telegra.ph page. The API's 64 KB
// budget is measured with non-ASCII escaped to \uXXXX, and a published run
// measured 32 bytes per Russian word, so the whole page — article plus sources
// list — must stay near 1500 words. The model reliably overshoots the per-section
// target by ~10%, which these numbers already account for.
const (
	targetSections   = 3
	wordsPerSection  = 370
	minStories       = 4
	maxStoriesInPlay = 25
	// minSectionWords is the floor below which a section is treated as a
	// truncated generation and expanded. Models sometimes stop after a couple
	// of paragraphs, which would leave the article far short of the target.
	minSectionWords = 220
)

type Publisher interface {
	PublishDigest(ctx context.Context, text string) (int64, error)
	Pin(ctx context.Context, messageID int64) error
}

type Generator struct {
	llm         adkmodel.LLM
	judge       adkmodel.LLM
	tavily      *tavily.Client
	store       store.DigestStore
	telegram    Publisher
	language    string
	siteBaseURL string
	ivRHash     string
	logger      *slog.Logger
	onPublished []func()
}

// New wires the digest generator. judge is a SEPARATE model used to fact-check
// each section against its source material; prompting alone does not stop the
// writer from inventing citable-looking specifics.
func New(
	llm adkmodel.LLM,
	judge adkmodel.LLM,
	tavilyClient *tavily.Client,
	st store.DigestStore,
	tg Publisher,
	language string,
	siteBaseURL string,
	ivRHash string,
	logger *slog.Logger,
) *Generator {
	return &Generator{
		llm:         llm,
		judge:       judge,
		tavily:      tavilyClient,
		store:       st,
		telegram:    tg,
		language:    language,
		siteBaseURL: siteBaseURL,
		ivRHash:     ivRHash,
		logger:      logger,
	}
}

// OnPublished registers fn to run after each digest is saved, whether or not
// its channel announcement then succeeds: the podcast worker hooks in here to
// start at once instead of waiting for its next poll, and a digest whose
// announcement failed still deserves a podcast (posted standalone). fn runs
// synchronously at the end of Run, so it must not block. Register hooks
// before the first Run; a nil fn is ignored.
func (g *Generator) OnPublished(fn func()) {
	if fn != nil {
		g.onPublished = append(g.onPublished, fn)
	}
}

type outline struct {
	Title    string           `json:"title"`
	Lead     string           `json:"lead"`
	Sections []outlineSection `json:"sections"`
}

type outlineSection struct {
	Heading string `json:"heading"`
	Focus   string `json:"focus"`
	Stories []int  `json:"stories"`
	Query   string `json:"query"`
}

// Run builds and publishes one digest for the [since, until) window.
func (g *Generator) Run(ctx context.Context, since, until time.Time) error {
	stories, err := g.store.RecentSummaries(ctx, since, until, maxStoriesInPlay)
	if err != nil {
		return fmt.Errorf("load recent summaries: %w", err)
	}
	if len(stories) < minStories {
		g.logger.Info("digest skipped, not enough stories", "count", len(stories))
		return nil
	}

	g.logger.Info("digest: building", "stories", len(stories), "since", since, "until", until)

	ol, err := g.buildOutline(ctx, stories)
	if err != nil {
		return fmt.Errorf("outline: %w", err)
	}
	g.logger.Info("digest: outline ready", "title", ol.Title, "sections", len(ol.Sections))

	var body strings.Builder
	var written []string
	var recaps []string

	for i, sec := range ol.Sections {
		text, err := g.writeSection(ctx, ol, sec, stories, recaps)
		if err != nil {
			g.logger.Warn("digest: section failed, skipping", "heading", sec.Heading, "err", err)
			continue
		}
		written = append(written, sec.Heading)
		// Later sections get the actual prose of earlier ones, not just their
		// headings — with headings alone the model re-explains the same facts.
		recaps = append(recaps, fmt.Sprintf("### %s\n%s", sec.Heading, truncate(oneLine(text), 900)))
		body.WriteString("## " + sec.Heading + "\n\n")
		body.WriteString(text + "\n\n")
		g.logger.Info("digest: section written", "n", i+1, "heading", sec.Heading, "words", len(strings.Fields(text)))
	}

	if len(written) == 0 {
		return fmt.Errorf("digest: no sections were written")
	}

	intro, err := g.writeIntro(ctx, ol, recaps)
	if err != nil {
		g.logger.Warn("digest: intro failed, using lead", "err", err)
		intro = ol.Lead
	}
	intro = stripEchoedTitle(intro, ol.Title)

	outro, err := g.writeOutro(ctx, ol, recaps)
	if err != nil {
		g.logger.Warn("digest: outro failed, omitting", "err", err)
		outro = ""
	}

	article := intro + "\n\n" + body.String()
	if outro != "" {
		article += "## Что это значит дальше\n\n" + outro + "\n"
	}

	slug, err := g.uniqueSlug(ctx, until)
	if err != nil {
		return fmt.Errorf("slug: %w", err)
	}
	url := g.siteURL("/digests/" + slug)

	// The article is stored, not published to a third-party page: the site
	// renders it, so the length is no longer capped by anyone else's limits.
	d := domain.Digest{
		Slug:        slug,
		Title:       ol.Title,
		Article:     article,
		URL:         url,
		Sources:     sourceLinks(citedStories(ol, stories)),
		PeriodStart: since,
		PeriodEnd:   until,
	}
	id, err := g.store.SaveDigest(ctx, d)
	if err != nil {
		return fmt.Errorf("save digest: %w", err)
	}
	g.logger.Info("digest: saved", "id", id, "url", url, "words", len(strings.Fields(article)))
	// Deferred so the hooks run after the announcement id is stored (the
	// podcast replies to it) and still run when announcing fails.
	defer g.firePublished()

	announce := fmt.Sprintf("%s<b>%s</b>\n\n%s\n\n<a href=\"%s\">Читать полностью →</a>",
		tglink.PreviewAnchor(url, g.ivRHash), escapeHTML(ol.Title), escapeHTML(shortSummary(intro)), url)

	msgID, err := g.telegram.PublishDigest(ctx, announce)
	if err != nil {
		// The digest is already stored and readable; say where.
		return fmt.Errorf("telegram announce (digest is at %s): %w", url, err)
	}

	// The announcement already went out; losing its id only means the podcast
	// is posted standalone instead of as a reply, so this must not fail the run.
	if err := g.store.SetDigestAnnouncement(ctx, id, msgID); err != nil {
		g.logger.Warn("digest: could not store announcement id", "err", err, "digest_id", id, "message_id", msgID)
	}

	// Pinning needs the "pin messages" admin right. Without it the announcement
	// still stands — losing the pin must not fail (and thus re-run) the digest.
	if err := g.telegram.Pin(ctx, msgID); err != nil {
		g.logger.Warn("digest: published but could not pin", "err", err, "message_id", msgID)
	}

	g.logger.Info("digest: done", "url", url, "sections", len(written))
	return nil
}

func (g *Generator) firePublished() {
	for _, fn := range g.onPublished {
		fn()
	}
}

// uniqueSlug builds the public URL segment, e.g. "2026-08-01" and, for the
// second digest of the same day, "2026-08-01-2".
func (g *Generator) uniqueSlug(ctx context.Context, at time.Time) (string, error) {
	base := at.In(time.Local).Format("2006-01-02")
	for i := 1; i < 20; i++ {
		slug := base
		if i > 1 {
			slug = fmt.Sprintf("%s-%d", base, i)
		}
		taken, err := g.store.SlugTaken(ctx, slug)
		if err != nil {
			return "", err
		}
		if !taken {
			return slug, nil
		}
	}
	return "", fmt.Errorf("no free slug for %s", base)
}

func (g *Generator) siteURL(path string) string {
	return strings.TrimRight(g.siteBaseURL, "/") + path
}

// shortSummary trims the intro to the first two sentences. The channel post is
// now a teaser — the full text lives on the site — so it must stay short without
// cutting mid-sentence.
func shortSummary(intro string) string {
	text := strings.TrimSpace(firstParagraph(intro))
	if text == "" {
		return ""
	}

	var out []rune
	sentences := 0
	runes := []rune(text)
	for i, r := range runes {
		out = append(out, r)
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		// A period followed by a lowercase letter is an abbreviation, not an end.
		if i+2 < len(runes) && runes[i+1] == ' ' && !isUpperRune(runes[i+2]) {
			continue
		}
		sentences++
		if sentences >= 2 {
			break
		}
	}

	s := strings.TrimSpace(string(out))
	if len([]rune(s)) > 400 {
		s = truncate(s, 400)
	}
	return s
}

func isUpperRune(r rune) bool {
	return r == []rune(strings.ToUpper(string(r)))[0] && r != []rune(strings.ToLower(string(r)))[0]
}

func sourceLinks(stories []domain.Summary) []domain.RelatedLink {
	out := make([]domain.RelatedLink, 0, len(stories))
	for _, s := range stories {
		link := s.ArticleURL
		if link == "" {
			link = s.DiscussURL
		}
		if link == "" || s.Title == "" {
			continue
		}
		out = append(out, domain.RelatedLink{Title: s.Title, URL: link})
	}
	return out
}

func (g *Generator) buildOutline(ctx context.Context, stories []domain.Summary) (outline, error) {
	prompt := fmt.Sprintf(`You are the editor of a %s-language tech channel, planning today's long-form daily review.

Below are today's stories, already ranked by how much they were discussed (score and comment count).
Group them into %d thematic sections. A section is a THEME that ties several stories together
(or one big story worth deep treatment) — not a list of unrelated items.

Rules:
- Pick the genuinely most-discussed and most consequential material. Ignore filler.
- Every section must have a clear angle, not just a topic label.
- "stories" lists the story NUMBERS that belong to that section (1-based, from the list below).
- "query" is a web-search query (English) that would surface useful extra background for that section.
- Headings and title in %s. The title must be catchy and specific — not "Дайджест за сегодня".

Respond with ONLY valid JSON, no other text:
{"title":"...","lead":"one-sentence hook in %s","sections":[{"heading":"...","focus":"what this section argues, 1-2 sentences","stories":[1,2],"query":"..."}]}

Today's stories:
%s`, g.language, targetSections, g.language, g.language, storyList(stories))

	raw, err := g.complete(ctx, prompt)
	if err != nil {
		return outline{}, err
	}

	var ol outline
	if err := json.Unmarshal([]byte(raw), &ol); err != nil {
		extracted, ok := extractJSON(raw)
		if !ok {
			return outline{}, fmt.Errorf("outline is not JSON: %.200s", raw)
		}
		if err := json.Unmarshal([]byte(extracted), &ol); err != nil {
			return outline{}, fmt.Errorf("parse outline: %w", err)
		}
	}
	if len(ol.Sections) == 0 {
		return outline{}, fmt.Errorf("outline has no sections")
	}
	if strings.TrimSpace(ol.Title) == "" {
		ol.Title = "Главное за день"
	}
	return ol, nil
}

func (g *Generator) writeSection(ctx context.Context, ol outline, sec outlineSection, stories []domain.Summary, recaps []string) (string, error) {
	material := sectionMaterial(sec, stories)
	if strings.TrimSpace(material) == "" {
		return "", fmt.Errorf("no material for section")
	}

	research := g.research(ctx, sec.Query)

	covered := "(это первая секция статьи)"
	if len(recaps) > 0 {
		covered = strings.Join(recaps, "\n\n")
	}

	prompt := fmt.Sprintf(`You are writing ONE section of a long-form daily tech review in %s.

Article title: %s
Section heading: %s
Section angle: %s

ALREADY WRITTEN EARLIER IN THIS ARTICLE (the reader has just read this — do not re-explain,
re-introduce, or re-cite any fact, figure or example that appears below; refer back in half a
sentence if you must, then add something new):
%s

Write ~%d words. This is the body of the section — do NOT repeat the heading, start with prose.

What makes this good:
- Explain the WHY and the mechanism, not just what happened. The reader wants to understand, not to be told.
- Connect the stories in this section to each other — show the pattern, the tension, or the disagreement.
- Where the community disagreed, present the strongest version of both sides.
- Plain, confident prose. No hype, no "в эпоху ИИ", no filler transitions, no meta-commentary.

FACTS — THE HARDEST RULE (violating it is worse than writing a bland section):
- Every number, date, version, price, parameter count, benchmark name, bug ID, person and company
  name you write MUST appear verbatim in the material below. If it is not there, you may NOT state it.
- Never invent identifiers that look citable: bug tracker IDs, CVE numbers, bounty amounts, model
  names, benchmark names, institutional attributions. A missing detail is fine; a fabricated one is not.
- Do not derive numbers ("about 17 600 actions", "roughly 30%%") — approximation of an invented figure
  is still invention. Use only figures present in the material.
- Do not date events. This digest covers the last 24 hours; only mention a date if the material states it.
- If two pieces of material disagree, say so instead of silently picking one.
- When you have no specifics for a claim, write the claim without them rather than inventing support.

RUSSIAN STYLE (the audience are Russian-speaking engineers; machine-translated prose is unacceptable):
- Write as a Russian tech author writes, not as a translation. If a phrase reads like it was carried
  over word-for-word from English, rewrite it.
- Never leave English words untranslated in running text (months, "frontier", "core", "report").
  Use the adopted Russian term, or the russified loanword people actually say (деплой, опенсорс,
  пулл-реквест, файн-тюнинг), or keep only short abbreviations as-is (API, CI/CD, PR, DRAM).
- Do not coin loanwords that do not exist in Russian ("харнесс", "триажер", "пет-репозиторий",
  "человеконаписанные", "пост-тренировка"). If unsure a word exists, use a plain Russian phrase.
- Keep terminology consistent inside the section — do not alternate "ядро"/"core" or "продакшн"/"продакшен".
- Banned as clichés: "как ни странно", "стоит отметить", "по обе стороны баррикад", "разложить по полочкам",
  "общая нить", "не фича, а среда", "демократизируют", "тому подтверждение".
- Do not end the section with a grand aphorism summarizing the industry. Stop when the facts stop.

Formatting:
- Plain text only. NO markdown bold/italic, NO backticks, NO HTML.
- Separate paragraphs with a blank line. You may use "- " bullets sparingly (max one short list).
- You may use "### " for a sub-heading if the section really needs one.
- SCRIPT: Cyrillic and Latin letters only. Never output Chinese, Japanese or Korean characters.
- Write in %s.

Material from today's stories:
%s
%s`, g.language, ol.Title, sec.Heading, sec.Focus, covered, wordsPerSection, g.language, material, research)

	// Models intermittently return an empty completion; one retry recovers the
	// section instead of leaving a hole in the article.
	text, err := g.complete(ctx, prompt)
	if err != nil || strings.TrimSpace(text) == "" {
		g.logger.Warn("digest: section attempt produced nothing, retrying", "heading", sec.Heading, "err", err)
		text, err = g.complete(ctx, prompt)
		if err != nil {
			return "", err
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("empty section")
	}
	if textguard.HasForeignScript(text) {
		g.logger.Warn("digest: section had CJK, retrying", "heading", sec.Heading)
		text, err = g.complete(ctx, prompt+"\n\nYour previous attempt contained Chinese/Japanese/Korean characters. Rewrite it cleanly using only Cyrillic and Latin script.")
		if err != nil {
			return "", err
		}
		if textguard.HasForeignScript(text) {
			return "", fmt.Errorf("section still contains foreign script")
		}
	}

	if n := len(strings.Fields(text)); n < minSectionWords {
		g.logger.Warn("digest: section too short, expanding", "heading", sec.Heading, "words", n)
		expanded, eerr := g.complete(ctx, fmt.Sprintf(`%s

You produced this draft, but it is far too short (%d words instead of ~%d):

%s

Rewrite it at the required length. Do not pad with filler or restate the same point in new words —
go deeper: mechanisms, concrete numbers, the strongest counter-argument, what it changes in practice,
and how the stories in this section relate to each other. Keep the same formatting rules.`,
			prompt, n, wordsPerSection, text))
		if eerr != nil {
			g.logger.Warn("digest: expansion failed, keeping short section", "heading", sec.Heading, "err", eerr)
		} else if !textguard.HasForeignScript(expanded) && len(strings.Fields(expanded)) > n {
			text = expanded
		}
	}

	text = g.stripUngroundedClaims(ctx, sec, material, research, text)

	return strings.TrimSpace(text), nil
}

// stripUngroundedClaims fact-checks a section against the material it was
// written from and rewrites it without whatever the checker could not find.
//
// The writing prompt already forbids inventing specifics, and that cut
// fabrications sharply — but not to zero: the model still likes to add a
// confident comparison attributed to a source that does not exist. A separate
// model doing the checking catches what the writer cannot see in itself.
// Failures here are non-fatal: we keep the original text rather than lose the section.
func (g *Generator) stripUngroundedClaims(ctx context.Context, sec outlineSection, material, research, text string) string {
	if g.judge == nil {
		return text
	}

	checkPrompt := fmt.Sprintf(`You are fact-checking a section of an article against the ONLY material its author was given.

Check ONLY hard, checkable specifics: numbers, percentages, dates, versions, parameter counts, prices,
bug/CVE identifiers, benchmark names, and source attributions ("по данным X", "в обзоре X", "согласно X").

Do NOT report any of the following — they are the author's job, not yours:
- analysis, interpretation, opinion, or argument ("этот аргумент звучит уже не как эстетика")
- transitions and connective sentences ("Внешние исследователи тоже вооружились моделями")
- references back to other sections of the same article
- general industry background that needs no source
A sentence with no number, identifier or source attribution in it is almost never your business.

Report a claim ONLY when it carries such a specific AND the material contains no basis for it: not the
figure, not a paraphrase, not the same fact in different units or rounding. Quote the smallest fragment
that contains the unsupported specific, not the whole paragraph. When in doubt, leave it out.

Respond with ONLY valid JSON, no other text:
{"unsupported": ["exact quote from the section", "..."]}
An empty list means everything checks out.

MATERIAL:
%s
%s

SECTION:
%s`, material, research, text)

	raw, err := g.completeWith(ctx, g.judge, checkPrompt)
	if err != nil {
		g.logger.Warn("digest: grounding check failed, keeping section", "heading", sec.Heading, "err", err)
		return text
	}

	var parsed struct {
		Unsupported []string `json:"unsupported"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		extracted, ok := extractJSON(raw)
		if !ok {
			g.logger.Warn("digest: grounding check returned no JSON, keeping section", "heading", sec.Heading)
			return text
		}
		if err := json.Unmarshal([]byte(extracted), &parsed); err != nil {
			g.logger.Warn("digest: grounding check unparsable, keeping section", "heading", sec.Heading, "err", err)
			return text
		}
	}
	// Precision filter. Checkers over-flag: left alone they strike out transitions
	// and the author's analysis, which guts the prose without removing a single
	// invented fact. Only claims carrying a checkable specific are worth a rewrite.
	claims := filterCheckable(parsed.Unsupported)
	if dropped := len(parsed.Unsupported) - len(claims); dropped > 0 {
		g.logger.Info("digest: ignoring flags without checkable specifics", "heading", sec.Heading, "dropped", dropped)
	}
	if len(claims) == 0 {
		return text
	}

	g.logger.Info("digest: removing ungrounded claims", "heading", sec.Heading, "count", len(claims), "claims", claims)

	var list strings.Builder
	for _, c := range claims {
		list.WriteString("- " + c + "\n")
	}

	fixed, err := g.complete(ctx, fmt.Sprintf(`Below is a section of your article. A fact-checker found these claims are NOT supported by the source material:

%s
Rewrite the section removing or defusing every one of them. Delete the unsupported specific, or restate
the point without it — do NOT replace one invented figure with another, and do NOT invent a citation.
Keep everything else intact: same language, same structure, same length, same formatting rules
(plain text, no markdown, no HTML, Cyrillic and Latin script only).

SECTION:
%s`, list.String(), text))
	if err != nil {
		g.logger.Warn("digest: rewrite after grounding check failed, keeping original", "heading", sec.Heading, "err", err)
		return text
	}

	fixed = strings.TrimSpace(fixed)
	// A rewrite that collapses the section is worse than the claim we were removing.
	if fixed == "" || textguard.HasForeignScript(fixed) || len(strings.Fields(fixed)) < len(strings.Fields(text))/2 {
		g.logger.Warn("digest: rewrite looked degenerate, keeping original", "heading", sec.Heading)
		return text
	}
	return fixed
}

// attributionRe matches a claim that leans on a source, which is the shape the
// writer fabricates most confidently ("в обзоре OpenRouter …").
var attributionRe = regexp.MustCompile(`(?i)(по данным|согласно|в обзоре|в отчёте|в отчете|со ссылкой на|исследовани\p{L}* \p{Lu})`)

// digitRe matches any digit — the cheapest reliable signal that a sentence
// carries a checkable specific rather than an argument.
var digitRe = regexp.MustCompile(`\d`)

func filterCheckable(claims []string) []string {
	var out []string
	for _, c := range claims {
		if digitRe.MatchString(c) || attributionRe.MatchString(c) {
			out = append(out, c)
		}
	}
	return out
}

func (g *Generator) writeIntro(ctx context.Context, ol outline, recaps []string) (string, error) {
	prompt := fmt.Sprintf(`Write the opening of a long-form daily tech review in %s.

Title: %s

THE ARTICLE AS ACTUALLY WRITTEN (these are the only topics that exist in it):
%s

~95 words, 2 paragraphs. Set up the connecting thread across these sections and why it matters.
- Promise ONLY what the sections above actually deliver. Do not announce topics that are not there,
  and do not promise to "separate the turning points from the noise" unless the text does that.
- Do not list the sections mechanically, and do not describe the article's own structure.
- Every specific you mention must already appear in the sections above. Invent nothing.
- Start directly with the first sentence. Do NOT print the title, a heading, or a restatement of the
  title as your first line — the title is already displayed above your text.
- Natural Russian, not a translation: no calques, no untranslated English words, no clichés
  ("стоит отметить", "как ни странно", "разложить по полочкам").
Plain text, no markdown, no HTML. Cyrillic and Latin script only. Write in %s.`,
		g.language, ol.Title, strings.Join(recaps, "\n\n"), g.language)

	return g.completeClean(ctx, prompt)
}

func (g *Generator) writeOutro(ctx context.Context, ol outline, recaps []string) (string, error) {
	prompt := fmt.Sprintf(`Write the closing section of a long-form daily tech review in %s.

Title: %s

THE ARTICLE AS ACTUALLY WRITTEN:
%s

~95 words. What to watch next, what is still unresolved, what would change the picture.
- Concrete and forward-looking. Do not re-summarize what was said above, and do not end on a
  grand aphorism about the industry.
- Name no facts, numbers or dates that do not already appear above.
- Natural Russian, no calques, no clichés.
Do not use a heading. Plain text, no markdown, no HTML. Cyrillic and Latin script only. Write in %s.`,
		g.language, ol.Title, strings.Join(recaps, "\n\n"), g.language)

	return g.completeClean(ctx, prompt)
}

// research pulls extra background for a section. Failures are non-fatal — the
// section is still written from the day's own material.
func (g *Generator) research(ctx context.Context, query string) string {
	if g.tavily == nil || strings.TrimSpace(query) == "" {
		return ""
	}
	results, err := g.tavily.Search(ctx, query, 4)
	if err != nil {
		g.logger.Warn("digest: research search failed", "query", query, "err", err)
		return ""
	}
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nAdditional background from the web (use it to add depth; cite nothing verbatim):\n")
	for _, r := range results {
		b.WriteString(fmt.Sprintf("- %s (%s): %s\n", r.Title, r.URL, truncate(r.Content, 700)))
	}
	return b.String()
}

func (g *Generator) complete(ctx context.Context, prompt string) (string, error) {
	return g.completeWith(ctx, g.llm, prompt)
}

func (g *Generator) completeWith(ctx context.Context, llm adkmodel.LLM, prompt string) (string, error) {
	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText(prompt, genai.RoleUser)},
		Config:   &genai.GenerateContentConfig{},
	}

	var out string
	for resp, err := range llm.GenerateContent(ctx, req, false) {
		if err != nil {
			return "", err
		}
		if resp.Content == nil {
			continue
		}
		for _, part := range resp.Content.Parts {
			if part.Text != "" {
				out = part.Text
			}
		}
	}
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("model returned no text")
	}
	return strings.TrimSpace(out), nil
}

func (g *Generator) completeClean(ctx context.Context, prompt string) (string, error) {
	text, err := g.complete(ctx, prompt)
	if err != nil {
		return "", err
	}
	if textguard.HasForeignScript(text) {
		return "", fmt.Errorf("output contains foreign script")
	}
	return text, nil
}

// --- helpers ---

func storyList(stories []domain.Summary) string {
	var b strings.Builder
	for i, s := range stories {
		b.WriteString(fmt.Sprintf("%d. [%d баллов, %d комментариев] %s\n   %s\n\n",
			i+1, s.Score, s.NumComments, s.Title, truncate(oneLine(s.Text), 400)))
	}
	return b.String()
}

func sectionMaterial(sec outlineSection, stories []domain.Summary) string {
	var b strings.Builder
	for _, n := range sec.Stories {
		if n < 1 || n > len(stories) {
			continue
		}
		s := stories[n-1]
		b.WriteString(fmt.Sprintf("### %s (%d баллов, %d комментариев)\nURL: %s\nОбсуждение: %s\n%s\n\n",
			s.Title, s.Score, s.NumComments, s.ArticleURL, s.DiscussURL, s.Text))
	}
	return b.String()
}

// citedStories returns, in outline order, the stories the article actually
// discusses. Listing every candidate story under "Источники" both promises more
// than the text delivers and wastes the page budget on links nothing references.
func citedStories(ol outline, stories []domain.Summary) []domain.Summary {
	seen := make(map[int]bool, len(stories))
	var out []domain.Summary
	for _, sec := range ol.Sections {
		for _, n := range sec.Stories {
			if n < 1 || n > len(stories) || seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, stories[n-1])
		}
	}
	if len(out) == 0 {
		return stories // outline gave no usable indices — fall back to everything
	}
	return out
}

// stripEchoedTitle drops a leading line that just repeats the article title.
// Telegraph already renders the title above the text, and the channel
// announcement quotes the opening — an echoed title shows up twice in a row.
func stripEchoedTitle(intro, title string) string {
	norm := func(s string) string {
		return strings.ToLower(strings.Trim(strings.Join(strings.Fields(s), " "), " .,:;—-–!?\"«»"))
	}
	target := norm(title)
	if target == "" {
		return intro
	}

	lines := strings.Split(strings.TrimSpace(intro), "\n")
	for len(lines) > 1 {
		first := strings.TrimSpace(lines[0])
		if first == "" {
			lines = lines[1:]
			continue
		}
		if norm(first) != target {
			break
		}
		lines = lines[1:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func firstParagraph(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "\n\n"); idx > 0 {
		s = s[:idx]
	}
	return truncate(oneLine(s), 350)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func extractJSON(text string) (string, bool) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start == -1 || end <= start {
		return "", false
	}
	return text[start : end+1], true
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
