package digest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"hackernews-summarizator/internal/fetcher/tavily"
)

// checkRig is a generator over a writer and a judge whose answers the test
// scripts, for the checks that run between writing and saving.
func checkRig(writer, judge *storyLLM) *Generator {
	g := New(writer, nil, nil, &fakeDigestStore{log: &eventLog{}}, &fakePublisher{log: &eventLog{}}, "Russian", "", "",
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if judge != nil {
		g.judge = judge
	}
	return g
}

// newportSection is a discussion paragraph with a detail the material never
// gives (the 49883471 run's subpoenas and oaths).
const newportSection = "Ньюпорт предлагает другой механизм: Конгресс с правом повестки, допрос под присягой. " +
	"Комментаторы сомневаются, что это поможет. Кто-то вспоминает слушания 2023 года. " +
	"Спор идёт о том, кого считать ответственным за действия модели."

func TestGroundingMisattributions(t *testing.T) {
	const flag = `{"unsupported":[],"misattributed":[{"who":"Ньюпорт","quote":"Конгресс с правом повестки"}]}`
	rewritten := strings.Repeat("Ньюпорт предлагает расследование, комментаторы сомневаются. ", 6)

	t.Run("a deep dive rewrites the words put in someone's mouth", func(t *testing.T) {
		writer := &storyLLM{reply: func(p string) string { return rewritten }}
		g := checkRig(writer, &storyLLM{reply: func(string) string { return flag }})
		got := g.stripUngroundedClaims(context.Background(), storyGenre, outlineSection{Heading: "Спор"}, "material", "", newportSection)
		if got != strings.TrimSpace(rewritten) {
			t.Errorf("section not rewritten: %q", got)
		}
		fixes := writer.containing("fact-checker found")
		if len(fixes) != 1 || !strings.Contains(fixes[0], "- «Конгресс с правом повестки» — attributed to Ньюпорт, but Ньюпорт did not say or write it\n") {
			t.Errorf("rewrite prompt: %q", fixes)
		}
	})
	t.Run("the daily digest ignores the list", func(t *testing.T) {
		writer := &storyLLM{}
		g := checkRig(writer, &storyLLM{reply: func(string) string { return flag }})
		if got := g.stripUngroundedClaims(context.Background(), dailyGenre, outlineSection{}, "material", "", newportSection); got != newportSection {
			t.Errorf("daily section changed: %q", got)
		}
		if len(writer.prompts) != 0 {
			t.Error("a daily section was rewritten over a misattribution")
		}
	})
	for name, reply := range map[string]string{
		"a quote not in the section": `{"misattributed":[{"who":"Ньюпорт","quote":"Сенат с правом вето"}]}`,
		"no one named":               `{"misattributed":[{"who":" ","quote":"Конгресс с правом повестки"}]}`,
	} {
		t.Run(name+" is ignored", func(t *testing.T) {
			writer := &storyLLM{}
			g := checkRig(writer, &storyLLM{reply: func(string) string { return reply }})
			if got := g.stripUngroundedClaims(context.Background(), storyGenre, outlineSection{}, "material", "", newportSection); got != newportSection {
				t.Errorf("section changed: %q", got)
			}
			if len(writer.prompts) != 0 {
				t.Error("rewritten over an unusable flag")
			}
		})
	}
}

// A flagged claim must not ship because the rewrite failed: one more try,
// then the flagged sentence is cut out.
func TestGroundingFallbackDropsTheFlaggedSentence(t *testing.T) {
	const flag = `{"unsupported":["Сама компания летом 2025 заявляла «более 120 тысяч камер»"]}`
	withoutFlagged := "Исследователь нашёл ключ ArcGIS в коде страницы. Через него открывались слои с камерами Falcon, " +
		"датчиками Raven и сетевые шлюзы Wing. Tom's Hardware насчитал 335 701 устройство.\n\n" +
		"Второй абзац о реакции Flock. Компания потребовала убрать карту."
	good := strings.Repeat("Полный переписанный текст без выдумки. ", 10)

	cases := []struct {
		name    string
		replies []string // the writer's answers to the rewrite, in order
		fail    bool
		want    string
		calls   int
	}{
		{"two short rewrites", []string{"Абзац.", "Снова абзац."}, false, withoutFlagged, 2},
		{"the rewrite call fails", nil, true, withoutFlagged, 1},
		{"a short rewrite, then a good one", []string{"Абзац.", good}, false, strings.TrimSpace(good), 2},
		{"foreign script, then empty", []string{"中文 " + good, " "}, false, withoutFlagged, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			writer := &storyLLM{
				reply: func(string) string {
					r := tc.replies[n]
					n++
					if strings.TrimSpace(r) == "" {
						return "…" // storyLLM treats "" as "use the default"
					}
					return r
				},
			}
			if tc.fail {
				writer.fail = func(string) error { return errors.New("writer down") }
			}
			g := checkRig(writer, &storyLLM{reply: func(string) string { return flag }})
			got := g.stripUngroundedClaims(context.Background(), dailyGenre, outlineSection{Heading: "ArcGIS"}, "material", "", flockSection)
			if got != tc.want {
				t.Errorf("got\n%q\nwant\n%q", got, tc.want)
			}
			if c := len(writer.containing("fact-checker found")); c != tc.calls {
				t.Errorf("%d rewrite calls, want %d", c, tc.calls)
			}
		})
	}

	// A flag the checker paraphrased cannot be cut: the section stays.
	writer := &storyLLM{reply: func(string) string { return "Коротко." }}
	g := checkRig(writer, &storyLLM{reply: func(string) string { return `{"unsupported":["в 2024 году было 7 случаев"]}` }})
	if got := g.stripUngroundedClaims(context.Background(), dailyGenre, outlineSection{}, "material", "", flockSection); got != flockSection {
		t.Errorf("a section without the flagged claim changed: %q", got)
	}
}

func TestGroundTitle(t *testing.T) {
	const material = "Ключ открывал ~300 000 устройств: около 170 000 камер и 130 000 других устройств."
	const title = "Как забытый ключ открыл 300 000 камер"
	flag := func(string) string { return `{"unsupported":["300 000 камер"]}` }

	cases := []struct {
		name    string
		judge   *storyLLM
		rewrite string
		want    string
	}{
		{"a flagged title is rewritten", &storyLLM{reply: flag}, "«Как забытый ключ открыл 300 000 устройств»", "Как забытый ключ открыл 300 000 устройств"},
		{"a clean title stays", &storyLLM{reply: func(string) string { return `{"unsupported":[]}` }}, "unused", title},
		{"the check fails", &storyLLM{fail: func(string) error { return errors.New("judge down") }}, "unused", title},
		{"the check is not JSON", &storyLLM{reply: func(string) string { return "всё хорошо" }}, "unused", title},
		{"the rewrite keeps the flagged fragment", &storyLLM{reply: flag}, "Забытый ключ и 300 000 камер", title},
		{"the rewrite is two lines", &storyLLM{reply: flag}, "Забытый ключ\nи устройства", title},
		{"the rewrite brings a new number", &storyLLM{reply: flag}, "Забытый ключ открыл 500 000 устройств", title},
		{"the rewrite has foreign script", &storyLLM{reply: flag}, "Забытый ключ 中文", title},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writer := &storyLLM{reply: func(string) string { return tc.rewrite }}
			g := checkRig(writer, tc.judge)
			if got := g.groundTitle(context.Background(), title, material); got != tc.want {
				t.Errorf("title %q, want %q", got, tc.want)
			}
		})
	}

	// No judge: no call at all.
	writer := &storyLLM{}
	if got := checkRig(writer, nil).groundTitle(context.Background(), title, material); got != title || len(writer.prompts) != 0 {
		t.Errorf("without a judge: %q, %d calls", got, len(writer.prompts))
	}
}

// The corrected title is what every later prompt, the saved digest and the
// reply under the post carry.
func TestRunStoryUsesTheCorrectedTitle(t *testing.T) {
	r := newStoryRig(true)
	r.llm.reply = func(p string) string {
		switch {
		case strings.Contains(p, "planning a long-form deep dive into ONE story"):
			return `{"title":"300 лабораторий под присягой","lead":"Коротко.","sections":[
				{"heading":"Что случилось","angle":"facts","focus":"Факты.","query":"q-what"}]}`
		case strings.Contains(p, "Write a new title"):
			return "Лаборатории под присягой"
		}
		return ""
	}
	r.judge.reply = func(p string) string {
		if strings.Contains(p, "fact-checking the TITLE") {
			return `{"unsupported":["300 лабораторий"]}`
		}
		return `{"unsupported":[]}`
	}
	d, err := r.g.RunStory(context.Background(), storySummary())
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Лаборатории под присягой" || r.store.saved.Title != d.Title {
		t.Errorf("title %q (saved %q)", d.Title, r.store.saved.Title)
	}
	for _, p := range append(r.llm.containing("You are writing ONE section"), r.llm.containing("Write the opening")...) {
		if strings.Contains(p, "300 лабораторий") || !strings.Contains(p, "Лаборатории под присягой") {
			t.Errorf("a prompt was not given the corrected title: %.200q", p)
		}
	}
	if !strings.Contains(r.pub.html, "<b>Лаборатории под присягой</b>") {
		t.Errorf("reply %q", r.pub.html)
	}
}

func TestCheckFraming(t *testing.T) {
	recaps := []string{"### Раздел\nDoppel подала жалобу от имени Flock. Суды могут использовать снимок."}
	const intro = "Flock потребовала убрать карту через подставную платформу Doppel. " +
		"Данные уже цитировали в судах. Вопрос в том, что будет дальше."
	flagIntro := func(p string) string {
		if strings.Contains(p, "TEXT:\n"+intro) {
			return `{"unsupported":["подставную платформу Doppel","уже цитировали в судах"]}`
		}
		return `{"unsupported":[]}`
	}
	fixed := "Flock потребовала убрать карту через платформу Doppel. Суды могут использовать эти данные. " +
		"Вопрос в том, что будет дальше."

	t.Run("flags without a digit are rewritten away", func(t *testing.T) {
		writer := &storyLLM{reply: func(string) string { return fixed }}
		judge := &storyLLM{reply: flagIntro}
		got, ok := checkRig(writer, judge).checkFraming(context.Background(), "opening", intro, recaps)
		if !ok || got != fixed {
			t.Errorf("got %q ok=%v", got, ok)
		}
		if n := len(judge.containing("You are checking the opening")); n != 2 {
			t.Errorf("%d checks, want the text and its rewrite", n)
		}
		rw := writer.containing("state what the article's sections do not")
		if len(rw) != 1 || !strings.Contains(rw[0], "- подставную платформу Doppel\n- уже цитировали в судах\n") {
			t.Errorf("rewrite prompt %q", rw)
		}
	})
	t.Run("the check fails: the text stays", func(t *testing.T) {
		got, ok := checkRig(&storyLLM{}, &storyLLM{fail: func(string) error { return errors.New("down") }}).
			checkFraming(context.Background(), "opening", intro, recaps)
		if !ok || got != intro {
			t.Errorf("got %q ok=%v", got, ok)
		}
	})
	t.Run("a flag that is not in the text is ignored", func(t *testing.T) {
		writer := &storyLLM{}
		got, ok := checkRig(writer, &storyLLM{reply: func(string) string { return `{"unsupported":["логи доступа за декабрь"]}` }}).
			checkFraming(context.Background(), "opening", intro, recaps)
		if !ok || got != intro || len(writer.prompts) != 0 {
			t.Errorf("got %q ok=%v, %d rewrites", got, ok, len(writer.prompts))
		}
	})
	t.Run("a degenerate rewrite: the flagged sentences are cut", func(t *testing.T) {
		got, ok := checkRig(&storyLLM{reply: func(string) string { return "Коротко." }}, &storyLLM{reply: flagIntro}).
			checkFraming(context.Background(), "opening", intro, recaps)
		if !ok || got != "Вопрос в том, что будет дальше." {
			t.Errorf("got %q ok=%v", got, ok)
		}
	})
	t.Run("still flagged after the rewrite, and nothing would be left", func(t *testing.T) {
		const bad = "Всё решили подставные платформы."
		judge := &storyLLM{reply: func(string) string { return `{"unsupported":["подставные платформы"]}` }}
		writer := &storyLLM{reply: func(string) string { return "Всё решили подставные платформы и суды." }}
		if _, ok := checkRig(writer, judge).checkFraming(context.Background(), "opening", bad, recaps); ok {
			t.Error("a text that is all flagged passed")
		}
	})
}

// An intro that stays flagged gives way to the outline's lead; an outro that
// does is left out.
func TestWriteArticleFallsBackOnFlaggedFraming(t *testing.T) {
	r := newStoryRig(true)
	r.llm.reply = func(p string) string {
		switch {
		case strings.HasPrefix(p, "Write the opening"):
			return "Всё решили подставные платформы."
		case strings.HasPrefix(p, "Write the closing section"):
			return "Решающим станет раскрытие логов."
		case strings.Contains(p, "state what the article's sections do not"):
			return "Коротко."
		}
		return ""
	}
	r.judge.reply = func(p string) string {
		switch {
		case strings.Contains(p, "You are checking the opening"):
			return `{"unsupported":["подставные платформы"]}`
		case strings.Contains(p, "You are checking the closing section"):
			return `{"unsupported":["раскрытие логов"]}`
		}
		return `{"unsupported":[]}`
	}
	if _, err := r.g.RunStory(context.Background(), storySummary()); err != nil {
		t.Fatal(err)
	}
	a := r.store.saved.Article
	if !strings.HasPrefix(a, "Коротко.\n\n## Что случилось") || strings.Contains(a, "подставные") {
		t.Errorf("the intro did not fall back to the lead: %.120q", a)
	}
	if strings.Contains(a, outroHeading) || strings.Contains(a, "логов") {
		t.Error("a flagged outro was kept")
	}
}

func TestUsedResults(t *testing.T) {
	results := []tavily.SearchResult{
		{Title: "Used", URL: "https://a.example/used", Content: "A fact."},
		{Title: "Unused", URL: "https://b.example/unused", Content: "Filler."},
	}
	for name, tc := range map[string]struct {
		judge *storyLLM
		want  []string
	}{
		"only what the section drew on": {&storyLLM{reply: func(string) string { return `{"used":[1, 1, 7]}` }}, []string{"Used"}},
		"none used":                     {&storyLLM{reply: func(string) string { return `{"used":[]}` }}, nil},
		"the judge fails: none listed":  {&storyLLM{fail: func(string) error { return errors.New("down") }}, nil},
		"not JSON: none listed":         {&storyLLM{reply: func(string) string { return "первый" }}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			g := checkRig(&storyLLM{}, tc.judge)
			var got []string
			for _, r := range g.usedResults(context.Background(), outlineSection{Heading: "H"}, "Текст.", "material", results) {
				got = append(got, r.Title)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("used %q, want %q", got, tc.want)
			}
		})
	}
	judge := &storyLLM{}
	if got := checkRig(&storyLLM{}, nil).usedResults(context.Background(), outlineSection{}, "Текст.", "m", results); got != nil {
		t.Errorf("without a judge: %+v", got)
	}
	if got := checkRig(&storyLLM{}, judge).usedResults(context.Background(), outlineSection{}, "Текст.", "m", nil); got != nil || len(judge.prompts) != 0 {
		t.Errorf("no results: %+v, %d calls", got, len(judge.prompts))
	}
}

// Social-network posts never reach a section or «Источники».
func TestSearchSkipsSocialNetworks(t *testing.T) {
	r := newStoryRig(false)
	r.web.extra = []tavily.SearchResult{
		{Title: "A post", URL: "https://www.facebook.com/cecilia.bio/posts/1", Content: "Opinion."},
		{Title: "A thread", URL: "https://m.x.com/someone/status/2", Content: "Opinion."},
		{Title: "Linked", URL: "https://linkedin.com/pulse/3", Content: "Opinion."},
		{Title: "Not social", URL: "https://example.com/x.com-review", Content: "Review."},
	}
	got := r.g.search(context.Background(), "q")
	var titles []string
	for _, res := range got {
		titles = append(titles, res.Title)
	}
	if want := []string{"Result for q", "The article again", "Not social"}; !slices.Equal(titles, want) {
		t.Errorf("results %q, want %q", titles, want)
	}
}
