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
	"net/url"
	"regexp"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/github"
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

// postSaveTimeout bounds what runs after a digest is saved: the channel
// announcement, its stored id and (for the daily digest) the pin. Those run
// detached from the caller's context, because the digest is committed and a
// cancel then (SIGTERM in a rolling update, the research job's deadline)
// would leave it unannounced with nothing to announce it later. 20 s fits two
// Telegram calls under the client's 10 s HTTP timeout, a 429 retry included,
// and the shutdown's 20 s wait.
const postSaveTimeout = 20 * time.Second

type Publisher interface {
	PublishDigest(ctx context.Context, text string) (int64, error)
	Pin(ctx context.Context, messageID int64) error
	// AnnounceReply posts html as a reply to the channel post replyTo and
	// returns the reply's message id: a story's deep dive is announced under
	// the post of the story itself.
	AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error)
}

// webClient is the part of the Tavily client the generator uses; the story
// deep dive's tests fake it.
type webClient interface {
	Search(ctx context.Context, query string, maxResults int) ([]tavily.SearchResult, error)
	Extract(ctx context.Context, urls []string) ([]tavily.ExtractResult, error)
}

// RepoReader reads a GitHub repository for a deep dive into it;
// *github.Client implements it.
type RepoReader interface {
	// DossierFor reads the repository rawURL points into; ok is false, with
	// nothing fetched, for a link that points into none.
	DossierFor(ctx context.Context, rawURL string) (github.Dossier, bool, error)
}

type Generator struct {
	llm         adkmodel.LLM
	judge       adkmodel.LLM
	web         webClient  // nil: no web research, no fresh fetch
	repos       RepoReader // nil: a repository is fetched as a page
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
	g := &Generator{
		llm:         llm,
		judge:       judge,
		store:       st,
		telegram:    tg,
		language:    language,
		siteBaseURL: siteBaseURL,
		ivRHash:     ivRHash,
		logger:      logger,
	}
	// A nil *tavily.Client stored in the interface would not compare equal
	// to nil, and the research step would call through it.
	if tavilyClient != nil {
		g.web = tavilyClient
	}
	return g
}

// ReadReposWith has a deep dive into a story that links a GitHub repository
// read the repository (its dossier) instead of fetching the repository's
// page. Call it before the first run; nil is ignored.
func (g *Generator) ReadReposWith(r RepoReader) {
	if r != nil {
		g.repos = r
	}
}

// OnPublished registers fn to run after each digest is saved, whether or not
// its channel announcement then succeeds: the podcast worker hooks in here to
// start at once instead of waiting for its next poll, and a digest whose
// announcement failed still deserves a podcast (posted standalone). fn runs
// synchronously at the end of Run and RunStory, so it must not block. Register
// hooks before the first run; a nil fn is ignored.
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
	// Angle is a deep dive's: "facts", "discussion" or "context" (see
	// discussionRule). The daily outline has none.
	Angle string `json:"angle"`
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

	art, err := g.writeArticle(ctx, dailyGenre, ol, func(sec outlineSection, recaps []string) (string, error) {
		return g.writeSection(ctx, ol, sec, stories, recaps)
	})
	if err != nil {
		return err
	}
	intro, article := art.intro, art.text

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
		Kind:        domain.DigestDaily,
	}
	id, err := g.store.SaveDigest(ctx, d)
	if err != nil {
		return fmt.Errorf("save digest: %w", err)
	}
	g.logger.Info("digest: saved", "id", id, "url", url, "words", len(strings.Fields(article)))
	// Deferred so the hooks run after the announcement id is stored (the
	// podcast replies to it) and still run when announcing fails.
	defer g.firePublished()
	// The digest is committed: announce it even if ctx is cancelled now (see
	// postSaveTimeout).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postSaveTimeout)
	defer cancel()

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

	g.logger.Info("digest: done", "url", url, "sections", art.sections)
	return nil
}

// article is the assembled text of a digest or a deep dive.
type article struct {
	intro    string // the opening, also the source of the announcement's teaser
	text     string // intro, "## " sections and the "## Что это значит дальше" outro
	sections int    // sections actually written
}

// writeArticle writes the sections of ol one by one with write, then the
// intro and the outro, and assembles the plain-text article both kinds share
// (the site renders it and the podcast writer splits it on "## "). A failed
// section is skipped; no section at all is an error.
func (g *Generator) writeArticle(ctx context.Context, gen genre, ol outline, write func(sec outlineSection, recaps []string) (string, error)) (article, error) {
	var body strings.Builder
	var written []string
	var recaps []string

	for i, sec := range ol.Sections {
		text, err := write(sec, recaps)
		if err != nil {
			g.logger.Warn("digest: section failed, skipping", "heading", sec.Heading, "err", err)
			continue
		}
		written = append(written, sec.Heading)
		// Later sections get the actual prose of earlier ones, not just their
		// headings — with headings alone the model re-explains the same facts.
		recaps = append(recaps, fmt.Sprintf("### %s\n%s", sec.Heading, truncate(oneLine(text), gen.recapRunes)))
		body.WriteString("## " + sec.Heading + "\n\n")
		body.WriteString(text + "\n\n")
		g.logger.Info("digest: section written", "n", i+1, "heading", sec.Heading, "words", len(strings.Fields(text)))
	}

	if len(written) == 0 {
		return article{}, fmt.Errorf("digest: no sections were written")
	}

	intro, err := g.writeIntro(ctx, gen, ol, recaps)
	if err != nil {
		g.logger.Warn("digest: intro failed, using lead", "err", err)
		intro = ol.Lead
	} else if checked, ok := g.checkFraming(ctx, "opening", intro, recaps); ok {
		intro = checked
	} else {
		g.logger.Warn("digest: intro still states what the sections do not, using lead")
		intro = ol.Lead
	}
	intro = stripEchoedTitle(intro, ol.Title)

	outro, err := g.writeOutro(ctx, gen, ol, recaps)
	if err != nil {
		g.logger.Warn("digest: outro failed, omitting", "err", err)
		outro = ""
	} else if checked, ok := g.checkFraming(ctx, "closing section", outro, recaps); ok {
		outro = checked
	} else {
		g.logger.Warn("digest: outro still states what the sections do not, omitting")
		outro = ""
	}

	text := intro + "\n\n" + body.String()
	if outro != "" {
		text += outroHeading + "\n\n" + outro + "\n"
	}
	return article{intro: intro, text: text, sections: len(written)}, nil
}

// outroHeading opens the closing block. The podcast writer recognises the
// outro by it (internal/podcast/article.go), so both kinds must use it.
const outroHeading = "## Что это значит дальше"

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
	return parseOutline(raw, "Главное за день")
}

// parseOutline reads the outline JSON, tolerating text around it. An empty
// title becomes defaultTitle.
func parseOutline(raw, defaultTitle string) (outline, error) {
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
		ol.Title = defaultTitle
	}
	return ol, nil
}

func (g *Generator) writeSection(ctx context.Context, ol outline, sec outlineSection, stories []domain.Summary, recaps []string) (string, error) {
	material := sectionMaterial(sec, stories)
	if strings.TrimSpace(material) == "" {
		return "", fmt.Errorf("no material for section")
	}
	return g.composeSection(ctx, dailyGenre, ol, sec, material, g.research(ctx, sec.Query), recaps)
}

// genre is the wording that differs between the daily review and a deep dive
// into one story. Everything else in the prompts — the facts rule, the
// Russian style, the formatting, the grounding check — is the house style
// both share, kept in one place (factsRules, russianStyleRules,
// formattingRules) so the two kinds cannot drift apart.
type genre struct {
	// kind names the text in each prompt's first line ("a long-form daily
	// tech review").
	kind string
	// craft is the "What makes this good" line between the mechanism line
	// and the disagreement line.
	craft string
	// disagree is the "What makes this good" line on the community's
	// disagreements. A deep dive sets it per section (see discussionRule).
	disagree string
	// dateRule is the facts rule about dating events.
	dateRule string
	// attributionRule, when set, ends the facts rules (it starts with a new
	// line and "- ").
	attributionRule string
	// checkAttributions makes the grounding check also report words put in
	// someone's mouth (see storyGroundingPrompt).
	checkAttributions bool
	// materialHeading introduces a section's material.
	materialHeading string
	// expandHint ends the list of what a too-short section may go deeper into.
	expandHint string
	// introBrief is what the ~95-word opening sets up.
	introBrief string
	// recapRunes is how much of each written section the later sections
	// (and the intro and outro) are shown.
	recapRunes int
}

// dailyGenre is the twice-a-day review of many stories. Its section prompts
// and grounding check are the ones the daily digest has always sent, byte
// for byte; its opening and closing share the deep dive's framing rules and
// check (framing.go), since nothing checked either kind's before.
var dailyGenre = genre{
	kind:            "long-form daily tech review",
	craft:           "Connect the stories in this section to each other — show the pattern, the tension, or the disagreement.",
	disagree:        "Where the community disagreed, present the strongest version of both sides.",
	dateRule:        "Do not date events. This digest covers the last 24 hours; only mention a date if the material states it.",
	materialHeading: "Material from today's stories:",
	expandHint:      "how the stories in this section relate to each other",
	introBrief:      "Set up the connecting thread across these sections and why it matters.",
	recapRunes:      900,
}

// factsRules is the house rule on facts, a format string: the genre's
// dateRule fills its %s, and a literal percent sign is written %%. Prompting
// alone cut fabrications sharply but not to zero, which is why the grounding
// check runs after it.
const factsRules = `FACTS — THE HARDEST RULE (violating it is worse than writing a bland section):
- Every number, date, version, price, parameter count, benchmark name, bug ID, person and company
  name you write MUST appear verbatim in the material below. If it is not there, you may NOT state it.
- Never invent identifiers that look citable: bug tracker IDs, CVE numbers, bounty amounts, model
  names, benchmark names, institutional attributions. A missing detail is fine; a fabricated one is not.
- Do not derive numbers ("about 17 600 actions", "roughly 30%%") — approximation of an invented figure
  is still invention. Use only figures present in the material.
- %s
- If two pieces of material disagree, say so instead of silently picking one.
- When you have no specifics for a claim, write the claim without them rather than inventing support.`

// russianStyleRules is the house style for Russian prose, the same for
// every kind of article.
const russianStyleRules = `RUSSIAN STYLE (the audience are Russian-speaking engineers; machine-translated prose is unacceptable):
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
- Do not end the section with a grand aphorism summarizing the industry. Stop when the facts stop.`

// formattingRules keeps the article plain text: the site renders it as is,
// and the podcast writer splits it on "## " headings. The %s is the language.
const formattingRules = `Formatting:
- Plain text only. NO markdown bold/italic, NO backticks, NO HTML.
- Separate paragraphs with a blank line. You may use "- " bullets sparingly (max one short list).
- You may use "### " for a sub-heading if the section really needs one.
- SCRIPT: Cyrillic and Latin letters only. Never output Chinese, Japanese or Korean characters.
- Write in %s.`

// composeSection writes one section from its material and web research,
// expands a truncated one, and runs the grounding check.
func (g *Generator) composeSection(ctx context.Context, gen genre, ol outline, sec outlineSection, material, research string, recaps []string) (string, error) {
	covered := "(это первая секция статьи)"
	if len(recaps) > 0 {
		covered = strings.Join(recaps, "\n\n")
	}

	prompt := fmt.Sprintf(`You are writing ONE section of a %s in %s.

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
- %s
- %s
- Plain, confident prose. No hype, no "в эпоху ИИ", no filler transitions, no meta-commentary.

%s

%s

%s

%s
%s
%s`, gen.kind, g.language, ol.Title, sec.Heading, sec.Focus, covered, wordsPerSection, gen.craft, gen.disagree,
		fmt.Sprintf(factsRules, gen.dateRule)+gen.attributionRule, russianStyleRules, fmt.Sprintf(formattingRules, g.language),
		gen.materialHeading, material, research)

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
and %s. Keep the same formatting rules.`,
			prompt, n, wordsPerSection, text, gen.expandHint))
		if eerr != nil {
			g.logger.Warn("digest: expansion failed, keeping short section", "heading", sec.Heading, "err", eerr)
		} else if !textguard.HasForeignScript(expanded) && len(strings.Fields(expanded)) > n {
			text = expanded
		}
	}

	text = g.stripUngroundedClaims(ctx, gen, sec, material, research, text)

	return strings.TrimSpace(text), nil
}

// stripUngroundedClaims fact-checks a section against the material it was
// written from and rewrites it without whatever the checker could not find.
//
// The writing prompt already forbids inventing specifics, and that cut
// fabrications sharply — but not to zero: the model still likes to add a
// confident comparison attributed to a source that does not exist. A separate
// model doing the checking catches what the writer cannot see in itself.
// A failed check keeps the section. A rewrite that fails or comes back short
// is tried once more, then the flagged sentences are cut out mechanically
// (dropClaimSentences) rather than shipped: in the 49884363 E2E the one
// fabrication the checker caught reached the article and the podcast because
// a short rewrite (1 in 4 replays of that prompt returned only the corrected
// paragraph) was answered by keeping the original.
func (g *Generator) stripUngroundedClaims(ctx context.Context, gen genre, sec outlineSection, material, research, text string) string {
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
	if gen.checkAttributions {
		checkPrompt = fmt.Sprintf(storyGroundingPrompt, material, research, text)
	}

	raw, err := g.completeWith(ctx, g.judge, checkPrompt)
	if err != nil {
		g.logger.Warn("digest: grounding check failed, keeping section", "heading", sec.Heading, "err", err)
		return text
	}

	var parsed struct {
		Unsupported   []string `json:"unsupported"`
		Misattributed []struct {
			Who   string `json:"who"`
			Quote string `json:"quote"`
		} `json:"misattributed"`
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

	var list strings.Builder
	for _, c := range claims {
		list.WriteString("- " + c + "\n")
	}
	flagged := claims
	if gen.checkAttributions {
		// A misattribution carries no digit, so filterCheckable would drop
		// it; its precision is a named person and a quote that is really in
		// the section.
		for _, m := range parsed.Misattributed {
			who, quote := strings.TrimSpace(m.Who), strings.TrimSpace(m.Quote)
			if who == "" || !containsClaim(text, quote) {
				g.logger.Info("digest: ignoring a misattribution flag", "heading", sec.Heading, "who", who, "quote", quote)
				continue
			}
			fmt.Fprintf(&list, "- «%s» — attributed to %s, but %s did not say or write it\n", quote, who, who)
			flagged = append(flagged, quote)
		}
	}
	if len(flagged) == 0 {
		return text
	}

	g.logger.Info("digest: removing ungrounded claims", "heading", sec.Heading, "count", len(flagged), "claims", flagged)

	rewrite := fmt.Sprintf(`Below is a section of your article. A fact-checker found these claims are NOT supported by the source material:

%s
Rewrite the section removing or defusing every one of them. Delete the unsupported specific, or restate
the point without it — do NOT replace one invented figure with another, and do NOT invent a citation.
Keep everything else intact: same language, same structure, same length, same formatting rules
(plain text, no markdown, no HTML, Cyrillic and Latin script only).

SECTION:
%s`, list.String(), text)
	for try := 1; try <= 2; try++ {
		fixed, err := g.complete(ctx, rewrite)
		if err != nil {
			g.logger.Warn("digest: rewrite after grounding check failed", "heading", sec.Heading, "err", err)
			break
		}
		fixed = strings.TrimSpace(fixed)
		// A rewrite that collapses the section is worse than the claim we were removing.
		if fixed == "" || textguard.HasForeignScript(fixed) || len(strings.Fields(fixed)) < len(strings.Fields(text))/2 {
			g.logger.Warn("digest: rewrite looked degenerate", "heading", sec.Heading, "try", try,
				"words", len(strings.Fields(fixed)), "was", len(strings.Fields(text)))
			continue
		}
		return fixed
	}
	return g.dropFlagged(sec.Heading, text, flagged)
}

// dropFlagged is the fallback when no usable rewrite came back: the sentences
// carrying the flagged claims go, the rest of the section stays. Flags that
// cannot be found in the section (the checker paraphrased) are logged and
// stay; with none found, or nothing left, the section is kept as it was.
func (g *Generator) dropFlagged(heading, text string, claims []string) string {
	out, dropped, missing := dropClaimSentences(text, claims)
	for _, c := range missing {
		g.logger.Warn("digest: flagged claim not found in section", "heading", heading, "claim", c)
	}
	if dropped == 0 || out == "" {
		g.logger.Warn("digest: rewrite unusable and nothing could be cut; keeping the section", "heading", heading)
		return text
	}
	g.logger.Info("digest: rewrite unusable, dropped flagged sentences", "heading", heading, "dropped", dropped,
		"words", len(strings.Fields(out)), "was", len(strings.Fields(text)))
	return out
}

// storyGroundingPrompt is a deep dive's grounding check: the daily check's
// "unsupported" list, plus a "misattributed" list. A deep dive's discussion
// section is built from «X предлагает / как замечает X», which the daily
// check leaves alone by design (analysis and argument are the author's), and
// words were put in real people's mouths: the 49883471 run credited the
// commenter jimmyjazz14 with a compiler analogy he never used and Newport
// with subpoenas, oaths and document requests his article never mentions,
// and the podcast quoted both («Именно так он и говорит»). Asking for a named
// "who" caught the Newport case 2 of 2 in a probe where a name-based filter
// on the "unsupported" list dropped it.
const storyGroundingPrompt = `You are fact-checking a section of an article against the ONLY material its author was given.
Fill two lists.

1. "unsupported": hard, checkable specifics. Check ONLY numbers, percentages, dates, versions, parameter counts,
prices, bug/CVE identifiers, benchmark names, and source attributions ("по данным X", "в обзоре X", "согласно X").
For this list, do NOT report any of the following — they are the author's job, not yours:
- analysis, interpretation, opinion, or argument ("этот аргумент звучит уже не как эстетика")
- transitions and connective sentences ("Внешние исследователи тоже вооружились моделями")
- references back to other sections of the same article
- general industry background that needs no source
Report a claim ONLY when it carries such a specific AND the material contains no basis for it: not the
figure, not a paraphrase, not the same fact in different units or rounding. Quote the smallest fragment
that contains the unsupported specific, not the whole paragraph. When in doubt, leave it out.

2. "misattributed": words put in someone's mouth. Every «X говорит / предлагает / сравнивает / замечает»,
«формулировка X», «как пишет X», and every sentence that develops X's position as X's, must match what X
wrote in the material (X is a commenter in the discussion, the article's author, or anyone the material
quotes). An analogy, example, proposal or concrete detail credited to X that X did not use is a
misattribution even without a number. The author's own argument, marked as the author's («можно добавить»,
«продолжая эту мысль»), is not. "who" is the person as the section names them; "quote" is the exact
fragment of the section that credits them with it.

Respond with ONLY valid JSON, no other text:
{"unsupported": ["exact quote from the section", "..."], "misattributed": [{"who": "name as in the section", "quote": "exact quote from the section"}]}
Empty lists mean everything checks out.

MATERIAL:
%s
%s

SECTION:
%s`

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

func (g *Generator) writeIntro(ctx context.Context, gen genre, ol outline, recaps []string) (string, error) {
	prompt := fmt.Sprintf(`Write the opening of a %s in %s.

Title: %s

THE ARTICLE AS ACTUALLY WRITTEN (these are the only topics that exist in it):
%s

~95 words, 2 paragraphs. %s
- Promise ONLY what the sections above actually deliver. Do not announce topics that are not there,
  and do not promise to "separate the turning points from the noise" unless the text does that.
- Do not list the sections mechanically, and do not describe the article's own structure.
- Every specific you mention must already appear in the sections above. Invent nothing.
- Do not characterise a company or person in a way the sections do not (e.g. «подставная»), and do not
  turn what the sections say may happen into something that already happened.
- Start directly with the first sentence. Do NOT print the title, a heading, or a restatement of the
  title as your first line — the title is already displayed above your text.
- Natural Russian, not a translation: no calques, no untranslated English words, no clichés
  ("стоит отметить", "как ни странно", "разложить по полочкам").
Plain text, no markdown, no HTML. Cyrillic and Latin script only. Write in %s.`,
		gen.kind, g.language, ol.Title, strings.Join(recaps, "\n\n"), gen.introBrief, g.language)

	return g.completeClean(ctx, prompt)
}

func (g *Generator) writeOutro(ctx context.Context, gen genre, ol outline, recaps []string) (string, error) {
	prompt := fmt.Sprintf(`Write the closing section of a %s in %s.

Title: %s

THE ARTICLE AS ACTUALLY WRITTEN:
%s

~95 words. What to watch next, what is still unresolved, what would change the picture.
- Concrete and forward-looking. Do not re-summarize what was said above, and do not end on a
  grand aphorism about the industry.
- Name no facts, numbers or dates that do not already appear above.
- Do not characterise a company or person in a way the sections do not, and do not turn what the
  sections say may happen into something that already happened.
- A forecast is a condition or an open question, not a named decisive event, and it introduces no
  object (logs, hearings, documents) the sections do not mention.
- Natural Russian, no calques, no clichés.
Do not use a heading. Plain text, no markdown, no HTML. Cyrillic and Latin script only. Write in %s.`,
		gen.kind, g.language, ol.Title, strings.Join(recaps, "\n\n"), g.language)

	return g.completeClean(ctx, prompt)
}

// research pulls extra background for a section. Failures are non-fatal — the
// section is still written from the day's own material.
func (g *Generator) research(ctx context.Context, query string) string {
	return formatResearch(g.search(ctx, query))
}

// search runs one web search for a section's query; nil on failure or when
// there is no web client.
func (g *Generator) search(ctx context.Context, query string) []tavily.SearchResult {
	if g.web == nil || strings.TrimSpace(query) == "" {
		return nil
	}
	results, err := g.web.Search(ctx, query, 4)
	if err != nil {
		g.logger.Warn("digest: research search failed", "query", query, "err", err)
		return nil
	}
	kept := results[:0:0]
	for _, r := range results {
		if socialPost(r.URL) {
			g.logger.Info("digest: skipping a social-network result", "query", query, "url", r.URL)
			continue
		}
		kept = append(kept, r)
	}
	return kept
}

// socialHosts are the social networks whose pages search results may be. A
// post there is one person's say, not background, and it would be listed as
// a deep dive's source: the 49884363 E2E put a personal Facebook post under
// «Источники» of an article about surveillance. Filtered where results are
// collected, so they reach neither the writer nor the list.
var socialHosts = []string{"facebook.com", "instagram.com", "x.com", "twitter.com", "tiktok.com", "linkedin.com", "threads.net"}

func socialPost(link string) bool {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range socialHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// formatResearch renders search results as the background block of a
// section prompt; "" when there are none.
func formatResearch(results []tavily.SearchResult) string {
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

// numberedResearch is formatResearch with each result numbered, so the check
// of which results a deep dive's section drew on (usedResults) can name them.
func numberedResearch(results []tavily.SearchResult) string {
	if len(results) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nAdditional background from the web (use it to add depth; cite nothing verbatim):\n")
	for i, r := range results {
		fmt.Fprintf(&b, "- [%d] %s (%s): %s\n", i+1, r.Title, r.URL, truncate(r.Content, 700))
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
			if part.Text != "" && !part.Thought {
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
