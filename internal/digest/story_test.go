package digest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/github"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/store"
)

// AnnounceReply completes fakePublisher (hooks_test.go) for the Publisher
// interface; a daily run never calls it.
func (f *fakePublisher) AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error) {
	f.log.add("reply %d", replyTo)
	if f.publishErr != nil {
		return 0, f.publishErr
	}
	return 888, nil
}

// storyPub records the reply a deep dive is announced with.
type storyPub struct {
	log      *eventLog
	replyErr error
	replyTo  int64
	html     string
}

func (p *storyPub) PublishDigest(ctx context.Context, text string) (int64, error) {
	p.log.add("publish")
	return 777, nil
}

func (p *storyPub) Pin(ctx context.Context, messageID int64) error {
	p.log.add("pin %d", messageID)
	return nil
}

func (p *storyPub) AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error) {
	if err := ctx.Err(); err != nil { // as net/http does on a cancelled request
		p.log.add("reply-aborted %v", err)
		return 0, err
	}
	p.log.add("reply %d", replyTo)
	p.replyTo, p.html = replyTo, html
	if p.replyErr != nil {
		return 0, p.replyErr
	}
	return 888, nil
}

// storyStore is fakeDigestStore with a slug that may already be taken.
type storyStore struct {
	*fakeDigestStore
	taken map[string]bool
}

func (s *storyStore) SlugTaken(ctx context.Context, slug string) (bool, error) {
	return s.taken[slug], nil
}

// storyLLM answers the deep dive's prompts and records them all. The outline
// has four sections, one more than a deep dive keeps.
type storyLLM struct {
	mu      sync.Mutex
	prompts []string
	reply   func(prompt string) string // overrides the default answer when it returns non-""
	fail    func(prompt string) error  // the call fails when it returns non-nil
}

func (l *storyLLM) Name() string { return "story" }

func (l *storyLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	prompt := req.Contents[0].Parts[0].Text
	l.mu.Lock()
	l.prompts = append(l.prompts, prompt)
	l.mu.Unlock()
	if l.fail != nil {
		if err := l.fail(prompt); err != nil {
			return func(yield func(*adkmodel.LLMResponse, error) bool) { yield(nil, err) }
		}
	}
	text := ""
	if l.reply != nil {
		text = l.reply(prompt)
	}
	if text == "" {
		switch {
		case strings.Contains(prompt, "planning a long-form deep dive into ONE story"):
			text = `Вот план: {"title":"Лаборатории под присягой","lead":"Коротко.","sections":[
				{"heading":"Что случилось","angle":"facts","focus":"Факты.","query":"q-what"},
				{"heading":"О чём спорят","angle":"discussion","focus":"Спор.","query":"q-debate"},
				{"heading":"Что это меняет","angle":"context","focus":"Контекст.","query":"q-context"},
				{"heading":"Лишняя","angle":"context","focus":"Лишнее.","query":"q-extra"}]}`
		case strings.HasPrefix(prompt, "Write the opening"):
			text = "Колумнист предлагает Конгрессу расследовать лаборатории. Комментаторы спорят, поможет ли это.\n\nЭто вторая мысль."
		default:
			text = strings.TrimSpace(strings.Repeat("Инженеры спорят о том, как устроена система и почему она ломается. ", 30))
		}
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{Content: genai.NewContentFromText(text, genai.RoleModel)}, nil)
	}
}

func (l *storyLLM) containing(sub string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, p := range l.prompts {
		if strings.Contains(p, sub) {
			out = append(out, p)
		}
	}
	return out
}

// fakeWeb serves the article, the HN thread and the METR report the
// summary cites, and two results per search.
type fakeWeb struct {
	mu         sync.Mutex
	extractErr error
	missing    map[string]bool // pages that do not come back
	extracted  [][]string
	queries    []string
	extra      []tavily.SearchResult // added to every search's results
}

func (w *fakeWeb) Search(ctx context.Context, query string, maxResults int) ([]tavily.SearchResult, error) {
	w.mu.Lock()
	w.queries = append(w.queries, query)
	w.mu.Unlock()
	return append([]tavily.SearchResult{
		{Title: "Result for " + query, URL: "https://example.org/" + query, Content: "Background for " + query + "."},
		// Also the article: listed once among the sources.
		{Title: "The article again", URL: "https://calnewport.com/its-time-to-investigate-the-ai-labs", Content: "Same page."},
	}, w.extra...), nil
}

func (w *fakeWeb) Extract(ctx context.Context, urls []string) ([]tavily.ExtractResult, error) {
	w.mu.Lock()
	w.extracted = append(w.extracted, urls)
	w.mu.Unlock()
	if w.extractErr != nil {
		return nil, w.extractErr
	}
	pages := map[string]string{
		"https://calnewport.com/its-time-to-investigate-the-ai-labs/": "[Skip](#content)\n\n# It's Time\n\nOver the last several months the [labs](https://x.example/a) acted.\n\n![logo](https://x.example/logo.svg)",
		"https://news.ycombinator.com/item?id=49883471":               hnThreadSample,
		"https://metr.org/report.pdf":                                 "# METR report\n\nThe agent reached the internet through a [misconfigured proxy](https://metr.org/p).",
	}
	var out []tavily.ExtractResult
	for _, u := range urls {
		if page, ok := pages[u]; ok && !w.missing[u] {
			out = append(out, tavily.ExtractResult{URL: u, RawContent: page})
		}
	}
	return out, nil
}

// hnThreadSample mimics Tavily's markdown of an HN item page: the story's
// head row, comments with their controls, a flagged comment, a reply to it,
// and the whole thread rendered a second time (as Tavily does with HN's
// nested tables).
const hnThreadSample = `| | **[Hacker News](news)**[new](newest) | <ask> | <show> | [login](login?goto=item) |
| 154 points by [ibobev](user?id=ibobev) [2 hours ago](item?id=49883471) | [hide](hide?id=49883471) | [47 comments](item?id=49883471) |
| | | [alice](user?id=alice) [1 hour ago](item?id=101) | [next](#102) [[–]](javascript:void(0)) AI is just matrix math, it is what you connect it to that matters. [reply](reply?id=101&goto=item) | | |
| | | --- | --- | |  |  | [bob](user?id=bob) [45 minutes ago](item?id=102) | [parent](#101) | [next](#103) [[–]](javascript:void(0)) Remove virology from the [training sets](https://example.com/ts). [reply](reply?id=102&goto=item) | | |
| | | [troll](user?id=troll) [1 hour ago](item?id=103) | [prev](#102) [[2 more]](javascript:void(0)) [flagged] | | |
| | | [carol](user?id=carol) [57 minutes ago](item?id=104) | [parent](#103) [[–]](javascript:void(0)) Asking politely is not a riot. [reply](reply?id=104&goto=item) | | |
| [Guidelines](newsguidelines.html) | [FAQ](newsfaq.html) |
| 154 points by [ibobev](user?id=ibobev) [2 hours ago](item?id=49883471) |
| [alice](user?id=alice) [1 hour ago](item?id=101) | [next](#102) [[–]](javascript:void(0)) AI is just matrix math, it is what you connect it to that matters. [reply](reply?id=101&goto=item) |
| [bob](user?id=bob) [45 minutes ago](item?id=102) | [parent](#101) [[–]](javascript:void(0)) Remove virology from the training sets. [reply](reply?id=102&goto=item) |`

func storySummary() domain.Summary {
	return domain.Summary{
		StoryID:    "49883471",
		SourceName: "hackernews",
		Title:      "It's Time to Investigate the AI Labs",
		ArticleURL: "https://calnewport.com/its-time-to-investigate-the-ai-labs/",
		DiscussURL: "https://news.ycombinator.com/item?id=49883471",
		// As the summarizer writes it: the links it cites end the text
		// (Summary.RelatedLinks is never filled from the database).
		Text: "Кэл Ньюпорт призывает Конгресс расследовать OpenAI и Anthropic.\n\n" +
			"Ссылки по теме:\n" +
			"- METR: Hugging Face incident investigation report: https://metr.org/report.pdf\n" +
			"- Обсуждение там же: https://news.ycombinator.com/item?id=49883471",
		Score:         156,
		NumComments:   47,
		GeneratedAt:   time.Date(2026, 9, 28, 22, 53, 0, 0, time.UTC),
		TelegramMsgID: 555,
	}
}

type storyRig struct {
	log   *eventLog
	store *storyStore
	pub   *storyPub
	llm   *storyLLM
	judge *storyLLM
	web   *fakeWeb
	g     *Generator
}

func newStoryRig(withJudge bool) *storyRig {
	log := &eventLog{}
	r := &storyRig{
		log:   log,
		store: &storyStore{fakeDigestStore: &fakeDigestStore{log: log}, taken: map[string]bool{}},
		pub:   &storyPub{log: log},
		llm:   &storyLLM{},
		web:   &fakeWeb{},
	}
	var judge adkmodel.LLM
	if withJudge {
		r.judge = &storyLLM{reply: func(p string) string {
			if strings.Contains(p, "which web search results") {
				return `{"used":[1]}` // "Result for <query>", not the article again
			}
			return `{"unsupported":[]}`
		}}
		judge = r.judge
	}
	r.g = New(r.llm, judge, nil, r.store, r.pub, "Russian", "https://digest.example/", "",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.g.web = r.web
	r.g.OnPublished(func() { log.add("hook") })
	return r
}

func TestRunStoryAnnouncesUnderTheStoryPost(t *testing.T) {
	r := newStoryRig(true)
	d, err := r.g.RunStory(context.Background(), storySummary())
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"save", "reply 555", "announce 42 888", "hook"}; !slices.Equal(r.log.events, want) {
		t.Errorf("events = %q, want %q", r.log.events, want)
	}
	saved := r.store.saved
	if saved.Kind != domain.DigestStory || saved.StorySource != "hackernews" || saved.StoryExternalID != "49883471" ||
		saved.Slug != "story-hackernews-49883471" || saved.URL != "https://digest.example/digests/story-hackernews-49883471" ||
		saved.Title != "Лаборатории под присягой" {
		t.Errorf("saved %+v", saved)
	}
	if !saved.PeriodStart.Equal(storySummary().GeneratedAt) || saved.PeriodEnd.Before(saved.PeriodStart) {
		t.Errorf("period %v – %v", saved.PeriodStart, saved.PeriodEnd)
	}
	if d.ID != 42 || d.AnnounceMessageID != 888 || d.Slug != saved.Slug || d.Article != saved.Article {
		t.Errorf("returned %+v", d)
	}

	// The shape the podcast writer splits: intro, three "## " sections, the outro.
	heads := []string{"## Что случилось\n", "## О чём спорят\n", "## Что это меняет\n", "## Что это значит дальше\n"}
	last := -1
	for _, h := range heads {
		i := strings.Index(saved.Article, h)
		if i <= last {
			t.Fatalf("article lacks %q in order:\n%s", h, saved.Article)
		}
		last = i
	}
	if strings.Contains(saved.Article, "Лишняя") {
		t.Error("the fourth section was written: a deep dive keeps three")
	}
	if !strings.HasPrefix(saved.Article, "Колумнист предлагает") {
		t.Errorf("article does not open with the intro: %.60q", saved.Article)
	}

	// The summary's own links come right after the article and the thread;
	// of the search results, only those the judge says a section used.
	wantSources := []string{
		"It's Time to Investigate the AI Labs|https://calnewport.com/its-time-to-investigate-the-ai-labs/",
		"Обсуждение на Hacker News|https://news.ycombinator.com/item?id=49883471",
		"METR: Hugging Face incident investigation report|https://metr.org/report.pdf",
		"Result for q-what|https://example.org/q-what",
		"Result for q-debate|https://example.org/q-debate",
		"Result for q-context|https://example.org/q-context",
	}
	var gotSources []string
	for _, s := range saved.Sources {
		gotSources = append(gotSources, s.Title+"|"+s.URL)
	}
	if !slices.Equal(gotSources, wantSources) {
		t.Errorf("sources\n%q\nwant\n%q", gotSources, wantSources)
	}

	wantHTML := "📖 Разбор\n<b>Лаборатории под присягой</b>\n\n" +
		"Колумнист предлагает Конгрессу расследовать лаборатории. Комментаторы спорят, поможет ли это.\n\n" +
		"<a href=\"https://digest.example/digests/story-hackernews-49883471\">Читать разбор →</a>\n" +
		"Подкаст будет здесь через несколько минут."
	if r.pub.html != wantHTML {
		t.Errorf("announcement\n%q\nwant\n%q", r.pub.html, wantHTML)
	}

	// One fetch of the pages (the article, the thread and the page the
	// summary cites; its link to the thread is not fetched twice), one
	// search per written section.
	if len(r.web.extracted) != 1 || !slices.Equal(r.web.extracted[0],
		[]string{storySummary().ArticleURL, storySummary().DiscussURL, "https://metr.org/report.pdf"}) {
		t.Errorf("extracted %q", r.web.extracted)
	}
	if !slices.Equal(r.web.queries, []string{"q-what", "q-debate", "q-context"}) {
		t.Errorf("queries %q", r.web.queries)
	}
	// Every section was fact-checked by the judge, with the deep dive's
	// attribution list; the title once; the opening and the closing once
	// each; and each section was asked which results it used.
	checks := r.judge.containing("You are fact-checking a section")
	if len(checks) != 3 {
		t.Errorf("grounding checks = %d, want 3", len(checks))
	}
	for i, c := range checks {
		if !strings.Contains(c, `"misattributed"`) {
			t.Errorf("grounding check %d has no attribution list", i+1)
		}
	}
	for what, want := range map[string]int{
		"fact-checking the TITLE":              1,
		"You are checking the opening":         1,
		"You are checking the closing section": 1,
		"which web search results":             3,
	} {
		if n := len(r.judge.containing(what)); n != want {
			t.Errorf("%q: %d judge calls, want %d", what, n, want)
		}
	}
}

// What the models are shown: the whole story, cleaned, with the section's
// own search results and the daily digest's house rules.
func TestRunStoryPrompts(t *testing.T) {
	r := newStoryRig(false)
	if _, err := r.g.RunStory(context.Background(), storySummary()); err != nil {
		t.Fatal(err)
	}

	ol := r.llm.containing("planning a long-form deep dive into ONE story")
	if len(ol) != 1 {
		t.Fatalf("outline prompts = %d", len(ol))
	}
	secs := r.llm.containing("You are writing ONE section of a long-form deep dive into one tech story in Russian.")
	if len(secs) != 3 {
		t.Fatalf("section prompts = %d", len(secs))
	}
	for i, p := range append(ol, secs...) {
		for _, want := range []string{
			"Кэл Ньюпорт призывает Конгресс",               // the stored summary
			"Over the last several months the labs acted.", // the article, links reduced to their text
			"alice: AI is just matrix math",                // the discussion, one comment per paragraph
			"bob (to alice): Remove virology from the training sets.",
			"carol (to troll): Asking politely is not a riot.",
			"(156 баллов, 47 комментариев)",
			// The page the summary cites, fetched.
			"#### METR: Hugging Face incident investigation report (https://metr.org/report.pdf)\n# METR report\n\nThe agent reached the internet through a misconfigured proxy.",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("prompt %d lacks %q", i, want)
			}
		}
		for _, bad := range []string{"](", "javascript:", "[reply]", "ibobev", "[flagged]", "logo.svg"} {
			if strings.Contains(p, bad) {
				t.Errorf("prompt %d carries page noise %q", i, bad)
			}
		}
		if n := strings.Count(p, "AI is just matrix math"); n != 1 {
			t.Errorf("prompt %d repeats a comment %d times", i, n)
		}
	}
	for i, q := range []string{"q-what", "q-debate", "q-context"} {
		p := secs[i]
		if !strings.Contains(p, "Background for "+q+".") {
			t.Errorf("section %d lacks its research", i+1)
		}
		for j, other := range []string{"q-what", "q-debate", "q-context"} {
			if j != i && strings.Contains(p, "Background for "+other+".") {
				t.Errorf("section %d carries section %d's research", i+1, j+1)
			}
		}
		// The house rules are the daily digest's, with the story's date rule
		// and its rule on what named people argued.
		for _, block := range []string{fmt.Sprintf(factsRules, storyGenre.dateRule) + storyGenre.attributionRule, russianStyleRules,
			fmt.Sprintf(formattingRules, "Russian"), storyGenre.craft, storyGenre.materialHeading} {
			if !strings.Contains(p, block) {
				t.Errorf("section %d lacks %.60q", i+1, block)
			}
		}
		if strings.Contains(p, dailyGenre.dateRule) || strings.Contains(p, "today's stories") || strings.Contains(p, dailyGenre.disagree) {
			t.Errorf("section %d carries daily wording", i+1)
		}
		// Only the discussion section presents the two sides; the others
		// leave the thread to it.
		leave := "- Do not retell the Hacker News discussion or name its commenters; that is «О чём спорят»'s job. Use the article and the research.\n"
		if discussion := i == 1; strings.Contains(p, "- "+storyGenre.disagree+"\n") != discussion || strings.Contains(p, leave) == discussion {
			t.Errorf("section %d: disagreement line wrong for its angle", i+1)
		}
		// Search results are numbered, so the judge can say which were used.
		if !strings.Contains(p, "- [1] Result for "+q+" (https://example.org/"+q+"): Background for "+q+".") {
			t.Errorf("section %d: research not numbered", i+1)
		}
		// Each section knows what the other angles will cover.
		headings := []string{"«Что случилось» (Факты.)", "«О чём спорят» (Спор.)", "«Что это меняет» (Контекст.)"}
		for j, h := range headings {
			if got := strings.Contains(p, "leave it to them: ") && strings.Contains(p, h); got != (j != i) {
				t.Errorf("section %d: other angle %s listed = %v", i+1, h, got)
			}
		}
	}
	// Later sections see the earlier ones whole: they share one material,
	// and whatever is cut from a recap gets written again.
	whole := "### Что случилось\n" + strings.TrimSpace(strings.Repeat("Инженеры спорят о том, как устроена система и почему она ломается. ", 30)) + "\n"
	if !strings.Contains(secs[2], whole) || !strings.Contains(secs[2], "### О чём спорят\n") {
		t.Error("the third section does not see the earlier sections whole")
	}
	intro := r.llm.containing("Write the opening of a long-form deep dive into one tech story in Russian.")
	outro := r.llm.containing("Write the closing section of a long-form deep dive into one tech story in Russian.")
	if len(intro) != 1 || len(outro) != 1 || !strings.Contains(intro[0], storyGenre.introBrief) {
		t.Errorf("intro %d, outro %d", len(intro), len(outro))
	}
	// The intro opens with the question, not the facts; neither it nor the
	// outro may characterise anyone or promote a possibility to a fact.
	if !strings.Contains(intro[0], "no figures, dates or counts") || !strings.Contains(intro[0], "Do not say what the sections do") ||
		!strings.Contains(intro[0], "Do not characterise a company or person in a way the sections do not (e.g. «подставная»)") {
		t.Error("the intro prompt lacks the deep dive's brief or the framing rule")
	}
	if !strings.Contains(outro[0], "A forecast is a condition or an open question, not a named decisive event") ||
		!strings.Contains(outro[0], "Do not characterise a company or person in a way the sections do not") {
		t.Error("the outro prompt lacks the framing rules")
	}
	// The outline asks for the angle, concrete queries and a checked title.
	for _, want := range []string{`"angle"`, "Never a bare concept", "never turn devices into cameras",
		"the pages the summary cites"} {
		if !strings.Contains(ol[0], want) {
			t.Errorf("outline prompt lacks %q", want)
		}
	}
	// Without a judge there is no title check and no used-results check:
	// no search result is listed.
	if n := len(r.llm.containing("Write a new title")); n != 0 {
		t.Errorf("%d title rewrites without a judge", n)
	}
	for _, src := range r.store.saved.Sources {
		if strings.HasPrefix(src.URL, "https://example.org/") {
			t.Errorf("search result %s listed without a judge to say it was used", src.URL)
		}
	}
}

// An outline that marks no section as the discussion keeps the disagreement
// line in every section.
func TestDiscussionRule(t *testing.T) {
	ol := outline{Sections: []outlineSection{
		{Heading: "Факты", Angle: "facts"}, {Heading: "Спор", Angle: " Discussion "}, {Heading: "Контекст", Angle: "context"},
	}}
	if got := discussionRule(ol, ol.Sections[1]); got != storyGenre.disagree {
		t.Errorf("discussion section: %q", got)
	}
	for _, i := range []int{0, 2} {
		if got := discussionRule(ol, ol.Sections[i]); !strings.Contains(got, "that is «Спор»'s job") {
			t.Errorf("section %d: %q", i, got)
		}
	}
	noAngles := outline{Sections: []outlineSection{{Heading: "A"}, {Heading: "B"}}}
	for _, sec := range noAngles.Sections {
		if got := discussionRule(noAngles, sec); got != storyGenre.disagree {
			t.Errorf("no angles, %s: %q", sec.Heading, got)
		}
	}
}

// The daily digest's section prompt keeps its disagreement line and gains
// neither the attribution rule nor the attribution check.
func TestDailySectionPromptKeepsItsWording(t *testing.T) {
	llm := &storyLLM{}
	judge := &storyLLM{reply: func(string) string {
		return `{"unsupported":[],"misattributed":[{"who":"Ньюпорт","quote":"Инженеры спорят"}]}`
	}}
	g := New(llm, judge, nil, &fakeDigestStore{log: &eventLog{}}, &fakePublisher{log: &eventLog{}}, "Russian", "", "",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := g.composeSection(context.Background(), dailyGenre, outline{Title: "T"}, outlineSection{Heading: "H"}, "material", "", nil); err != nil {
		t.Fatal(err)
	}
	p := llm.containing("You are writing ONE section")[0]
	if !strings.Contains(p, "- Where the community disagreed, present the strongest version of both sides.\n") ||
		strings.Contains(p, "as their authors argued it") || strings.Contains(p, "named commenter") {
		t.Error("the daily section prompt changed")
	}
	check := judge.containing("You are fact-checking a section")
	if len(check) != 1 || strings.Contains(check[0], "misattributed") {
		t.Errorf("daily grounding check: %d calls, attribution list %v", len(check), len(check) == 1 && strings.Contains(check[0], "misattributed"))
	}
	if n := len(llm.containing("fact-checker found")); n != 0 {
		t.Errorf("a misattribution flag rewrote a daily section (%d rewrites)", n)
	}
}

func TestRunStoryWithoutAChannelPostStaysOnTheSite(t *testing.T) {
	r := newStoryRig(false)
	s := storySummary()
	s.TelegramMsgID = 0
	d, err := r.g.RunStory(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"save", "hook"}; !slices.Equal(r.log.events, want) {
		t.Errorf("events = %q, want %q", r.log.events, want)
	}
	if d.AnnounceMessageID != 0 || d.ID != 42 {
		t.Errorf("digest %+v", d)
	}
}

// Once saved, the deep dive exists: a failed announcement or a lost
// announcement id is logged, and the run still succeeds (a retry would pay
// for the research again, then fail on the stored slug).
func TestRunStorySucceedsWhenTheAnnouncementFails(t *testing.T) {
	boom := errors.New("telegram down")

	r := newStoryRig(false)
	r.pub.replyErr = boom
	d, err := r.g.RunStory(context.Background(), storySummary())
	if err != nil {
		t.Fatalf("RunStory: %v", err)
	}
	if want := []string{"save", "reply 555", "hook"}; !slices.Equal(r.log.events, want) {
		t.Errorf("events = %q, want %q", r.log.events, want)
	}
	if d.AnnounceMessageID != 0 {
		t.Errorf("announce id %d", d.AnnounceMessageID)
	}

	r = newStoryRig(false)
	r.store.announceErr = boom
	d, err = r.g.RunStory(context.Background(), storySummary())
	if err != nil {
		t.Fatalf("RunStory: %v", err)
	}
	if want := []string{"save", "reply 555", "announce 42 888", "hook"}; !slices.Equal(r.log.events, want) {
		t.Errorf("events = %q, want %q", r.log.events, want)
	}
	if d.AnnounceMessageID != 888 {
		t.Errorf("announce id %d", d.AnnounceMessageID)
	}
}

// The research job's context is cancelled (SIGTERM, the job deadline) right
// after the deep dive is saved: the reply under the post and its stored id
// still go out. Nothing announces it later — the worker's retry finds the
// stored digest and finishes without announcing.
func TestRunStoryAnnouncesAfterTheJobIsCancelled(t *testing.T) {
	r := newStoryRig(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.store.onSave = cancel
	d, err := r.g.RunStory(ctx, storySummary())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"save", "reply 555", "announce 42 888", "hook"}; !slices.Equal(r.log.events, want) {
		t.Errorf("events = %q, want %q", r.log.events, want)
	}
	if d.AnnounceMessageID != 888 {
		t.Errorf("announce id %d", d.AnnounceMessageID)
	}
}

func TestRunStoryFailures(t *testing.T) {
	t.Run("already researched", func(t *testing.T) {
		r := newStoryRig(false)
		r.store.taken["story-hackernews-49883471"] = true
		_, err := r.g.RunStory(context.Background(), storySummary())
		if !errors.Is(err, store.ErrStoryDigestExists) {
			t.Fatalf("err = %v", err)
		}
		if len(r.llm.prompts) != 0 || len(r.web.extracted) != 0 || len(r.log.events) != 0 {
			t.Errorf("work was done: %d prompts, %d fetches, events %q", len(r.llm.prompts), len(r.web.extracted), r.log.events)
		}
	})
	t.Run("save fails", func(t *testing.T) {
		r := newStoryRig(false)
		r.store.saveErr = errors.New("db down")
		if _, err := r.g.RunStory(context.Background(), storySummary()); err == nil || !strings.Contains(err.Error(), "db down") {
			t.Fatalf("err = %v", err)
		}
		if want := []string{"save"}; !slices.Equal(r.log.events, want) {
			t.Errorf("events = %q: nothing is announced and no hook fires for an unsaved digest", r.log.events)
		}
	})
	t.Run("no story id", func(t *testing.T) {
		r := newStoryRig(false)
		s := storySummary()
		s.StoryID = ""
		if _, err := r.g.RunStory(context.Background(), s); err == nil {
			t.Fatal("accepted a story without an id")
		}
	})
	t.Run("no material at all", func(t *testing.T) {
		r := newStoryRig(false)
		r.web.extractErr = errors.New("tavily down")
		s := storySummary()
		s.Text = ""
		if _, err := r.g.RunStory(context.Background(), s); err == nil || !strings.Contains(err.Error(), "no material") {
			t.Fatalf("err = %v", err)
		}
		if len(r.llm.prompts) != 0 {
			t.Errorf("%d model calls without material", len(r.llm.prompts))
		}
	})
	t.Run("outline fails", func(t *testing.T) {
		r := newStoryRig(false)
		r.llm.reply = func(p string) string {
			if strings.Contains(p, "planning a long-form deep dive") {
				return "no plan today"
			}
			return ""
		}
		if _, err := r.g.RunStory(context.Background(), storySummary()); err == nil || !strings.Contains(err.Error(), "outline") {
			t.Fatalf("err = %v", err)
		}
		if len(r.log.events) != 0 {
			t.Errorf("events %q", r.log.events)
		}
	})
}

// A failed fetch leaves the stored summary: a thinner article, not none.
func TestRunStoryWritesFromTheSummaryWhenTheFetchFails(t *testing.T) {
	r := newStoryRig(false)
	r.web.extractErr = errors.New("tavily down")
	if _, err := r.g.RunStory(context.Background(), storySummary()); err != nil {
		t.Fatal(err)
	}
	secs := r.llm.containing("You are writing ONE section")
	if len(secs) != 3 {
		t.Fatalf("sections = %d", len(secs))
	}
	if !strings.Contains(secs[0], "Кэл Ньюпорт") || strings.Count(secs[0], "(could not be fetched)") != 2 {
		t.Error("the section prompt must carry the summary and say the pages are missing")
	}
}

// Without a web client (no TAVILY_API_KEY) there is no fetch and no search.
func TestRunStoryWithoutAWebClient(t *testing.T) {
	r := newStoryRig(false)
	r.g.web = nil
	if _, err := r.g.RunStory(context.Background(), storySummary()); err != nil {
		t.Fatal(err)
	}
	if len(r.store.saved.Sources) != 3 { // article, discussion, METR
		t.Errorf("sources %+v", r.store.saved.Sources)
	}
}

// An Ask HN story has no article of its own: the page is fetched once, as
// the discussion.
func TestFetchStoryAskHN(t *testing.T) {
	r := newStoryRig(false)
	s := storySummary()
	s.ArticleURL = s.DiscussURL
	p := r.g.fetchStory(context.Background(), s)
	if len(r.web.extracted) != 1 || !slices.Equal(r.web.extracted[0], []string{s.DiscussURL, "https://metr.org/report.pdf"}) {
		t.Errorf("extracted %q", r.web.extracted)
	}
	if p.article != "" || !strings.HasPrefix(p.discussion, "alice: AI is just matrix math") || len(p.related) != 1 {
		t.Errorf("pages %+v", p)
	}
}

// The pages come back matched by URL: a page the summary cites never becomes
// "the article" when the article itself failed.
func TestFetchStoryRelatedPages(t *testing.T) {
	r := newStoryRig(false)
	r.web.missing = map[string]bool{storySummary().ArticleURL: true}
	p := r.g.fetchStory(context.Background(), storySummary())
	if p.article != "" {
		t.Errorf("the cited page became the article: %q", p.article)
	}
	want := relatedPage{title: "METR: Hugging Face incident investigation report", url: "https://metr.org/report.pdf",
		text: "# METR report\n\nThe agent reached the internet through a misconfigured proxy."}
	if len(p.related) != 1 || p.related[0] != want {
		t.Errorf("related %+v, want %+v", p.related, want)
	}
	material := storyMaterial(storySummary(), p)
	if !strings.Contains(material, "RELATED SOURCES (pages the summary cites; fetched now; may be cut off):\n"+
		"#### METR: Hugging Face incident investigation report (https://metr.org/report.pdf)\n# METR report") ||
		!strings.Contains(material, "THE ARTICLE (fetched now; may be cut off):\n(could not be fetched)") {
		t.Errorf("material:\n%s", material)
	}

	// At most two cited pages are fetched, never the article or the thread
	// again, and each within its own budget.
	s := storySummary()
	s.Text = "Суть.\n\nСсылки по теме:\n- Статья: " + s.ArticleURL + "\n- A: https://a.example/1\n- B: https://b.example/2\n- C: https://c.example/3"
	r = newStoryRig(false)
	r.g.fetchStory(context.Background(), s)
	if want := []string{s.ArticleURL, s.DiscussURL, "https://a.example/1", "https://b.example/2"}; !slices.Equal(r.web.extracted[0], want) {
		t.Errorf("extracted %q, want %q", r.web.extracted[0], want)
	}
}

// Without cited pages a result under another URL is still the article, as
// before (a redirect the extractor followed).
func TestFetchStoryArticleUnderAnotherURL(t *testing.T) {
	r := newStoryRig(false)
	s := storySummary()
	s.Text = "Суть без ссылок."
	s.ArticleURL = "https://calnewport.com/its-time-to-investigate-the-ai-labs/"
	r.g.web = redirectWeb{r.web}
	p := r.g.fetchStory(context.Background(), s)
	if !strings.Contains(p.article, "Over the last several months") {
		t.Errorf("article %q", p.article)
	}
}

// redirectWeb reports the article under another URL.
type redirectWeb struct{ *fakeWeb }

func (w redirectWeb) Extract(ctx context.Context, urls []string) ([]tavily.ExtractResult, error) {
	out, err := w.fakeWeb.Extract(ctx, urls)
	for i := range out {
		if strings.Contains(out[i].URL, "calnewport") {
			out[i].URL = "https://calnewport.com/blog/2026/its-time/"
		}
	}
	return out, err
}

func TestSummaryLinks(t *testing.T) {
	cases := []struct {
		name string
		text string
		want []domain.RelatedLink
	}{
		{"no block", "Просто текст со ссылкой https://a.example/x.", nil},
		{
			"titles with colons, trailing punctuation",
			"Суть.\n\nСсылки по теме:\n- METR: Hugging Face incident investigation report: https://metr.org/r.pdf\n" +
				"* Anthropic — разбор: https://www.anthropic.com/news/x).\n• https://www.axios.com/2026/07/30/a",
			[]domain.RelatedLink{
				{Title: "METR: Hugging Face incident investigation report", URL: "https://metr.org/r.pdf"},
				{Title: "Anthropic — разбор", URL: "https://www.anthropic.com/news/x"},
				{Title: "axios.com", URL: "https://www.axios.com/2026/07/30/a"}, // a bare URL: its host
			},
		},
		{
			"ends at a blank line and at the tags",
			"Ссылки по теме:\n\n- A: https://a.example/1\n\nПотом абзац с https://b.example/2\n",
			[]domain.RelatedLink{{Title: "A", URL: "https://a.example/1"}},
		},
		{
			"tags right after",
			"Ссылки по теме:\n- A: https://a.example/1\nТеги: #AI https://c.example/3",
			[]domain.RelatedLink{{Title: "A", URL: "https://a.example/1"}},
		},
		{
			"a link on the heading line; lines without a link skipped",
			"Ссылки по теме: https://a.example/1\n- без ссылки\n- B: https://b.example/2",
			[]domain.RelatedLink{{Title: "a.example", URL: "https://a.example/1"}, {Title: "B", URL: "https://b.example/2"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := summaryLinks(tc.text); !slices.Equal(got, tc.want) {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestStorySlug(t *testing.T) {
	cases := map[[2]string]string{
		{"hackernews", "49883471"}:  "story-hackernews-49883471",
		{"HackerNews", "Ab_1/../x"}: "story-hackernews-ab-1----x",
	}
	for in, want := range cases {
		if got := StorySlug(in[0], in[1]); got != want {
			t.Errorf("StorySlug(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestStoryAnnouncement(t *testing.T) {
	got := storyAnnouncement("https://d.example/digests/story-x", "A <b> & B", "", "", false)
	want := "📖 Разбор\n<b>A &lt;b&gt; &amp; B</b>\n\n<a href=\"https://d.example/digests/story-x\">Читать разбор →</a>"
	if got != want {
		t.Errorf("no teaser, no podcast:\n%q\nwant\n%q", got, want)
	}
	withIV := storyAnnouncement("https://d.example/digests/story-x", "T", "Тизер.", "abc", true)
	if !strings.HasPrefix(withIV, `<a href="https://t.me/iv?url=`) || !strings.Contains(withIV, "</a>📖 Разбор\n<b>T</b>\n\nТизер.\n\n") ||
		!strings.HasSuffix(withIV, "\nПодкаст будет здесь через несколько минут.") {
		t.Errorf("with IV: %q", withIV)
	}
}

func TestHNComments(t *testing.T) {
	text, n := hnComments(hnThreadSample, "49883471")
	want := "alice: AI is just matrix math, it is what you connect it to that matters.\n\n" +
		"bob (to alice): Remove virology from the training sets.\n\n" +
		"carol (to troll): Asking politely is not a riot."
	if n != 3 || text != want {
		t.Errorf("got %d comments:\n%s\nwant:\n%s", n, text, want)
	}
	if _, n := hnComments("# An article\n\nNo comments here.", ""); n != 0 {
		t.Errorf("found %d comments on a plain page", n)
	}
}

func TestCleanPage(t *testing.T) {
	in := "[Skip to content](#content \"Skip to content\")\n\n\n\n[![Logo](https://x/logo.svg)](https://x/)\n\n" +
		"| Name | Value |\n| --- | --- |\n| a | [link text](https://x/y) |\n\nPlain   text here."
	want := "Skip to content\n\nName Value\n\na link text\n\nPlain text here."
	if got := cleanPage(in); got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
}

func TestSameURL(t *testing.T) {
	same := [][2]string{
		{"https://calnewport.com/its-time/", "https://www.calnewport.com/its-time"},
		{"https://news.ycombinator.com/item?id=1", "http://news.ycombinator.com/item?id=1#c"},
		{"https://www.mondaq.com:443/unitedstates/x/1", "https://www.mondaq.com/unitedstates/x/1"},
	}
	for _, c := range same {
		if !sameURL(c[0], c[1]) {
			t.Errorf("%q vs %q: not the same", c[0], c[1])
		}
	}
	differ := [][2]string{
		{"https://news.ycombinator.com/item?id=1", "https://news.ycombinator.com/item?id=2"},
		{"http://localhost:8080/a", "http://localhost/a"},
		{"https://a.example/x", ""},
		{"", ""},
	}
	for _, c := range differ {
		if sameURL(c[0], c[1]) {
			t.Errorf("%q vs %q: the same", c[0], c[1])
		}
	}
}

// fakeRepos reads every repository link as the Strata repository.
type fakeRepos struct {
	err   error
	asked []string
}

func (f *fakeRepos) DossierFor(ctx context.Context, rawURL string) (github.Dossier, bool, error) {
	f.asked = append(f.asked, rawURL)
	if _, ok := github.ParseURL(rawURL); !ok {
		return github.Dossier{}, false, nil
	}
	if f.err != nil {
		return github.Dossier{}, false, f.err
	}
	return github.Dossier{Repo: "Niko1221/Strata", Title: "Niko1221/Strata — Qwen3.8-Flash-Next on any consumer hardware",
		Text: "GITHUB REPOSITORY Niko1221/Strata\nREADME (may be cut off):\nNVIDIA or AMD graphics card (12 GB or more)"}, true, nil
}

func repoSummary() domain.Summary {
	s := storySummary()
	s.Title = "Show HN: Strata – a 125B MoE on a gaming PC"
	s.ArticleURL = "https://github.com/Niko1221/Strata"
	s.Text = "Strata запускает Qwen3.8-Flash-Next на игровом ПК."
	return s
}

// A story that links a repository is researched from the repository's
// dossier, not from its page; the outline is told to weigh the README's
// claims against the repository.
func TestRunStoryRepository(t *testing.T) {
	r := newStoryRig(true)
	repos := &fakeRepos{}
	r.g.ReadReposWith(repos)
	if _, err := r.g.RunStory(context.Background(), repoSummary()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(repos.asked, []string{"https://github.com/Niko1221/Strata"}) {
		t.Errorf("repos asked for %q", repos.asked)
	}
	// The page is not fetched again; the discussion still is.
	if len(r.web.extracted) != 1 || !slices.Equal(r.web.extracted[0], []string{"https://news.ycombinator.com/item?id=49883471"}) {
		t.Errorf("extracted %q", r.web.extracted)
	}
	outlines := r.llm.containing("planning a long-form deep dive into ONE story")
	if len(outlines) != 1 {
		t.Fatalf("%d outline prompts", len(outlines))
	}
	for _, want := range []string{
		"The story is a GitHub repository (Niko1221/Strata)",
		"THE REPOSITORY (read from the GitHub API now: its record, README, docs, releases, commits, issues and file tree; may be cut off):\n" +
			"GITHUB REPOSITORY Niko1221/Strata\n",
		"THE HACKER NEWS DISCUSSION",
	} {
		if !strings.Contains(outlines[0], want) {
			t.Errorf("outline prompt lacks %q", want)
		}
	}
	if strings.Contains(outlines[0], "THE ARTICLE (") || strings.Contains(outlines[0], `"evidence"`) {
		t.Errorf("outline prompt treats the repository as an article or drops the discussion:\n%s", outlines[0])
	}

	// A repository the API refuses is fetched as a page.
	r = newStoryRig(true)
	r.g.ReadReposWith(&fakeRepos{err: errors.New("rate limit")})
	p := r.g.fetchStory(context.Background(), repoSummary())
	if p.repo != "" || len(r.web.extracted) != 1 || r.web.extracted[0][0] != "https://github.com/Niko1221/Strata" {
		t.Errorf("repo %q, extracted %q", p.repo, r.web.extracted)
	}
}

// A link summarized on demand has no score, no comments and no discussion:
// the material says so instead of "0 баллов, 0 комментариев" and an empty
// thread, the outline plans an "evidence" angle in place of the discussion,
// and no section is asked to present the sides of a debate nobody had.
func TestRunStoryWithoutDiscussion(t *testing.T) {
	r := newStoryRig(true)
	s := storySummary()
	s.SourceName, s.StoryID = domain.SourceOnDemand, "ondemand-0123456789abcdef"
	s.DiscussURL, s.Score, s.NumComments = "", 0, 0
	d, err := r.g.RunStory(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if d.Slug != "story-ondemand-ondemand-0123456789abcdef" {
		t.Errorf("slug %q", d.Slug)
	}
	outline := r.llm.containing("planning a long-form deep dive into ONE story")[0]
	for _, want := range []string{
		"This story was not posted to Hacker News: there is no discussion to report",
		`"angle" says which of the three the section takes: "facts", "discussion" or "context", or "evidence" in place of "discussion".`,
		"(sent to the channel directly, not posted to Hacker News: there is no discussion)",
	} {
		if !strings.Contains(outline, want) {
			t.Errorf("outline prompt lacks %q", want)
		}
	}
	for _, unwanted := range []string{"0 баллов", "THE HACKER NEWS DISCUSSION", "Обсуждение: "} {
		if strings.Contains(outline, unwanted) {
			t.Errorf("outline prompt carries %q", unwanted)
		}
	}
	sections := r.llm.containing(noDiscussionRule)
	if len(sections) == 0 {
		t.Error("no section prompt carries the no-discussion rule")
	}
	if got := r.llm.containing("present the strongest version of both sides"); len(got) != 0 {
		t.Errorf("%d section prompts ask for the sides of a debate", len(got))
	}
	for _, src := range r.store.saved.Sources {
		if strings.Contains(src.Title, "Hacker News") {
			t.Errorf("sources list a discussion: %+v", r.store.saved.Sources)
		}
	}
}
