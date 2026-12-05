package podcast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
)

func scriptTestLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// scriptFakeLLM answers from a function of the prompt and records every prompt.
// Calls are serialized, so the reply function may keep counters.
type scriptFakeLLM struct {
	name  string
	mu    sync.Mutex
	calls []string
	reply func(prompt string) (string, genai.FinishReason, error)
}

func (f *scriptFakeLLM) Name() string { return f.name }

func (f *scriptFakeLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		prompt := req.Contents[0].Parts[0].Text
		f.mu.Lock()
		f.calls = append(f.calls, prompt)
		text, finish, err := f.reply(prompt)
		f.mu.Unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		yield(&adkmodel.LLMResponse{Content: genai.NewContentFromText(text, genai.RoleModel), FinishReason: finish}, nil)
	}
}

func (f *scriptFakeLLM) promptsContaining(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, p := range f.calls {
		if strings.Contains(p, sub) {
			out = append(out, p)
		}
	}
	return out
}

const scriptTestArticle = `Сегодня две истории про обещания, которые расходятся с реальностью.

## Подписки дорожают
OpenAI урезала лимиты подписки вдвое, а цена осталась прежней. Комментаторы недовольны.

## Камеры никого не нашли
Пилот распознавания лиц в Лондоне за полгода не дал ни одного ареста, но его продлили.

## Что это значит дальше
Стоит следить за ответом регуляторов.`

func scriptTestDigest() domain.Digest {
	return domain.Digest{
		Slug:        "2026-09-29-2",
		Title:       "Обещания против реальности",
		Article:     scriptTestArticle,
		PeriodStart: time.Date(2026, 9, 29, 4, 17, 0, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 9, 29, 18, 0, 0, 0, time.UTC),
		PublishedAt: time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
	}
}

const (
	fakeOpening = `A: Привет, это «Дайджест Хакер Ньюс», вечерний выпуск. Я Марина, со мной Олег.

B: Привет всем, рад снова быть в эфире.

A: Сегодня у нас истории про обещания, которые расходятся с реальностью.

Б: Звучит как обычный рабочий понедельник.

A: Сначала подписки, потом камеры, которые никого не нашли.

B: Ладно, давай начнём с подписок.`

	fakeSection1Cut = "A: Начнём с подписок. Опен Эй Ай урезала лимиты вдвое.\nB: И что говорят пользователи"

	fakeSection1 = `A: Начнём с подписок. Компания OpenAI урезала лимиты подписки вдвое.
B: Именно. Лимиты стали меньше, а цена осталась той же.
A: Согласен, и комментаторы этим очень недовольны.
B: В 2026 году такое уже было, честно говоря.
A: Возможно, но в источнике про это ничего не сказано.
B: Справедливо, не будем придумывать лишнего.
A: Главное здесь в том, что ценность подписки упала.
B: Звучит как тихое повышение цены, как ни крути.`

	fakeSection2 = `A: Теперь про камеры в Лондоне, которые никого не нашли.
B: Звучит как дорогая игрушка без результата.
A: За полгода пилот не дал ни одного ареста.
B: И что, его закрыли после такого провала?
A: Нет, наоборот, его продлили ещё раз.
A: Это важно. По данным Гартнера, сорок процентов городов уже внедрили такие камеры. Посмотрим, что будет дальше.
B: Мне кажется, это всё ради отчётности, а не ради безопасности.
B: Посмотрим, как на это ответят регуляторы.`

	fakeClosing = `A: Что дальше? Стоит следить за ответом регуляторов.
B: То есть регуляторы пока молчат?
A: Именно. Ответа от регуляторов пока нет, и это главное.
B: Тогда и выводы делать рано, подождём их реакции.
A: Текст выпуска со ссылками на все источники есть на сайте и в нашем телеграм-канале.
B: Спасибо, что слушали, и до встречи через неделю.
B: Пока, Марина.`
)

var (
	numberedLineRe = regexp.MustCompile(`(?m)^(\d+)\. [^:]+: (.*)$`)
	problemLineRe  = regexp.MustCompile(`(?m)^(\d+): (.*)$`)
)

// scriptLineOf finds the global number of the first numbered line containing sub.
func scriptLineOf(prompt, sub string) int {
	for _, m := range numberedLineRe.FindAllStringSubmatch(prompt, -1) {
		if strings.Contains(m[2], sub) {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return -1
}

type scriptScenario struct {
	section1Calls int
	judgeCalls    map[string]int
}

func (sc *scriptScenario) writer(prompt string) (string, genai.FinishReason, error) {
	stop := genai.FinishReasonStop
	switch {
	case strings.Contains(prompt, "YOUR PART: the opening"):
		return fakeOpening, stop, nil
	case strings.Contains(prompt, "YOUR PART: the conversation about topic 1 of 2"):
		sc.section1Calls++
		if sc.section1Calls == 1 {
			// The provider's "length" finish arrives as an unspecified reason.
			return fakeSection1Cut, "", nil
		}
		return fakeSection1, stop, nil
	case strings.Contains(prompt, "YOUR PART: the conversation about topic 2 of 2"):
		return fakeSection2, stop, nil
	case strings.Contains(prompt, "YOUR PART: the closing"):
		return fakeClosing, stop, nil
	case strings.HasPrefix(prompt, "Below is part of the script"):
		block := prompt[strings.Index(prompt, "LINES TO REWRITE:"):]
		var out []string
		for _, m := range problemLineRe.FindAllStringSubmatch(block, -1) {
			switch {
			case strings.Contains(m[2], "contains digits"):
				out = append(out, m[1]+"|В две тысячи двадцать шестом году такое уже было, честно говоря.")
			case strings.Contains(m[2], "too short"):
				out = append(out, m[1]+"|До встречи, Марина, и спасибо за беседу.")
			case strings.Contains(m[2], "unsupported attribution"):
				// Collapses the turn: must be refused, twice.
				out = append(out, m[1]+"|Посмотрим, что будет дальше с этим.")
			}
		}
		return "Вот исправления:\n" + strings.Join(out, "\n"), stop, nil
	}
	return "", "", fmt.Errorf("unexpected writer prompt: %.80q", prompt)
}

func (sc *scriptScenario) judge(prompt string) (string, genai.FinishReason, error) {
	stop := genai.FinishReasonStop
	key := ""
	switch {
	case strings.Contains(prompt, "рад снова быть в эфире"):
		key = "opening"
	case strings.Contains(prompt, "ценность подписки упала"):
		key = "section1"
	case strings.Contains(prompt, "Гартнера"):
		key = "section2"
	case strings.Contains(prompt, "подождём их реакции"):
		key = "closing"
	}
	sc.judgeCalls[key]++
	switch key {
	case "opening":
		if sc.judgeCalls[key] == 1 {
			return "Everything looks fine to me.", stop, nil // not JSON: retried
		}
		return `{"unsupported":[]}`, stop, nil
	case "section1":
		n := scriptLineOf(prompt, "Начнём с подписок")
		return fmt.Sprintf(`{"unsupported":[{"line":%d,"quote":"совсем другая цитата","kind":"number","source_says":"nothing"}]}`, n), stop, nil
	case "section2":
		n := scriptLineOf(prompt, "Гартнера")
		return fmt.Sprintf("```json\n{\"unsupported\":[{\"line\":%d,\"quote\":\"По данным Гартнера, сорок процентов городов\",\"kind\":\"attribution\",\"source_says\":\"nothing\"}]}\n```", n), stop, nil
	case "closing":
		return `{"unsupported":[{"line":`, stop, nil // truncated twice: not checked
	}
	return "", "", fmt.Errorf("unexpected judge prompt")
}

func TestWritePipeline(t *testing.T) {
	sc := &scriptScenario{judgeCalls: map[string]int{}}
	writer := &scriptFakeLLM{name: "writer", reply: sc.writer}
	judge := &scriptFakeLLM{name: "judge", reply: sc.judge}
	w := NewWriter(writer, judge, scriptTestShow, "Russian", scriptTestLogger())

	script, st, err := w.WriteWithStats(context.Background(), scriptTestDigest())
	if err != nil {
		t.Fatal(err)
	}
	text := script.String()
	t.Logf("script:\n%s\nstats: %+v", text, st)

	if len(script.Segments) != 4 || script.Names != scriptTestNames {
		t.Fatalf("segments = %d, names = %v", len(script.Segments), script.Names)
	}
	if !strings.HasPrefix(text, "Марина: Привет, это «Дайджест Хакер Ньюс»") {
		t.Errorf("script starts %.60q", text)
	}
	for _, want := range []string{
		"Олег: Звучит как обычный рабочий понедельник.",           // Cyrillic Б label
		"Начнём с подписок. Компания Опен Эй Ай урезала",          // dictionary, not a fix call
		"Олег: Лимиты стали меньше, а цена осталась той же.",      // «Именно.» trimmed
		"В две тысячи двадцать шестом году такое уже было",        // digit fixed
		"Марина: Это важно. Посмотрим, что будет дальше.",         // unsupported sentence dropped
		"Олег: То есть регуляторы пока молчат, да?",               // confirmation marked
		"Марина: Ответа от регуляторов пока нет, и это главное.",  // «Именно.» trimmed
		"Марина: Согласна, и комментаторы этим очень недовольны.", // host A's gender
		"Олег: Спасибо, что слушали, и до завтрашнего утра.",      // invented cadence replaced
		"Олег: Пока, Марина, до завтрашнего утра.",                // bare goodbye extended, no fix call
	} {
		if !strings.Contains(text, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	for _, bad := range []string{"Гартнера", "OpenAI", "2026", "И что говорят пользователи", "Именно.", "через неделю", "беседу"} {
		if strings.Contains(text, bad) {
			t.Errorf("script still contains %q", bad)
		}
	}

	// No glossary call: the only Latin name (OpenAI) is in the dictionary.
	want := WriteStats{
		WriterCalls: 5 + 3, Regenerated: 1, BrandsReplaced: 1, GateTurns: 1,
		JudgeFlags: 1, JudgeDropped: 1, JudgeUnchecked: 1,
		FixLines: 2, FixApplied: 1, FixRejected: 2, SentenceDrops: 1,
		OpenersTrimmed: 2, QuestionsMarked: 1, GoodbyesLonger: 1, FarewellsFixed: 1, GenderFixed: 1,
	}
	got := st
	got.Turns, got.Runes, got.Elapsed = 0, 0, 0
	if got != want {
		t.Errorf("stats:\n got %+v\nwant %+v", got, want)
	}
	if st.Turns != script.NumTurns() || st.Runes != script.Runes() || st.Turns != 6+8+8+7 {
		t.Errorf("turns/runes: %+v vs %d/%d", st, script.NumTurns(), script.Runes())
	}
	if sc.judgeCalls["opening"] != 2 || sc.judgeCalls["closing"] != 2 || sc.judgeCalls["section1"] != 1 {
		t.Errorf("judge calls = %v", sc.judgeCalls)
	}

	// What the models were shown.
	opening := writer.promptsContaining("YOUR PART: the opening")[0]
	for _, want := range []string{"Episode: вечерний выпуск, двадцать девятое сентября.", "«Дайджест Хакер Ньюс»",
		"A is Марина, a woman", "1. Подписки дорожают\n2. Камеры никого не нашли\n(These headings"} {
		if !strings.Contains(opening, want) {
			t.Errorf("opening prompt lacks %q", want)
		}
	}
	sec1 := writer.promptsContaining("topic 1 of 2")
	if len(sec1) != 2 || strings.Contains(sec1[0], "OpenAI") || !strings.Contains(sec1[0], "Опен Эй Ай урезала лимиты") {
		t.Errorf("section 1 prompt must carry the transcribed article (calls: %d)", len(sec1))
	}
	sec2 := writer.promptsContaining("topic 2 of 2")[0]
	if !strings.Contains(sec2, "B: Звучит как тихое повышение цены, как ни крути.") || strings.Contains(sec2, "Олег: Звучит") {
		t.Error("section 2 prompt lacks the previous turns in A/B form")
	}
	closing := writer.promptsContaining("YOUR PART: the closing")[0]
	if !strings.Contains(closing, DailyFraming.SignoffNote) || !strings.Contains(closing, "Стоит следить за ответом регуляторов.") {
		t.Error("closing prompt lacks the sign-off note or the outro")
	}
	if !strings.Contains(closing, "by name with «до завтрашнего утра»") {
		t.Error("the evening closing prompt lacks the farewell")
	}
	if !strings.Contains(sec1[1], "NAMES: the SOURCE spells these names the way the listener must hear them; write them exactly so, declined as usual: Опен Эй Ай.") ||
		strings.Contains(sec2, "NAMES:") {
		t.Error("NAMES must list the dictionary names of the part, and only of the part")
	}
	fixes := writer.promptsContaining("LINES TO REWRITE:")
	if len(fixes) != 3 {
		t.Errorf("fix calls = %d, want 3 (2 segments, then 1 retry)", len(fixes))
	}
	for _, p := range fixes {
		if !strings.Contains(p, "1. Пиши только кириллицей.") || strings.Contains(p, "{{") {
			t.Error("fix prompt lacks the speech rules or has placeholders left")
		}
	}
	if len(writer.promptsContaining("(the source says: nothing)")) != 2 {
		t.Error("the fact flag was not sent to the fixer in both rounds")
	}
	jp := judge.promptsContaining("You are fact-checking")
	if len(jp) != 6 || !strings.Contains(jp[0], "dated 29 September 2026") || !strings.Contains(jp[0], "Опен Эй Ай урезала") {
		t.Errorf("judge prompts = %d", len(jp))
	}
}

func TestWriteFailsWhenTheWriterCannotAnswer(t *testing.T) {
	writer := &scriptFakeLLM{name: "writer", reply: func(string) (string, genai.FinishReason, error) {
		return "", "", errors.New("provider down")
	}}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	_, st, err := w.WriteWithStats(context.Background(), scriptTestDigest())
	if err == nil || !strings.Contains(err.Error(), "provider down") {
		t.Fatalf("err = %v", err)
	}
	if st.WriterCalls != 2 {
		t.Errorf("writer calls = %d, want one retry", st.WriterCalls)
	}
	if _, err := w.Write(context.Background(), domain.Digest{Slug: "x"}); err == nil {
		t.Error("empty article accepted")
	}
}

func TestWriteWithoutJudgeAndWithACutOffThatStaysCut(t *testing.T) {
	sc := &scriptScenario{judgeCalls: map[string]int{}}
	writer := &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		if strings.Contains(p, "topic 2 of 2") {
			// Cut off both times: the half-finished last turn is dropped.
			return fakeSection2 + "\nA: И последнее, что стоит", "", nil
		}
		return sc.writer(p)
	}}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	script, st, err := w.WriteWithStats(context.Background(), scriptTestDigest())
	if err != nil {
		t.Fatal(err)
	}
	if st.JudgeUnchecked != 4 || st.JudgeFlags != 0 {
		t.Errorf("no judge must mean unchecked, not clean: %+v", st)
	}
	if st.Regenerated != 2 || st.CutOffTrimmed != 1 {
		t.Errorf("regenerated = %d, cut-off trimmed = %d", st.Regenerated, st.CutOffTrimmed)
	}
	if strings.Contains(script.String(), "И последнее, что стоит") {
		t.Error("cut-off turn was kept")
	}
	// Without a judge the invented attribution survives: this is exactly why
	// the judge is mandatory in production.
	if !strings.Contains(script.String(), "Гартнера") {
		t.Error("unexpected change without a judge")
	}
}

func TestWriteSectionlessArticle(t *testing.T) {
	sc := &scriptScenario{judgeCalls: map[string]int{}}
	writer := &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		if strings.Contains(p, "topic 1 of 1") {
			return fakeSection2, genai.FinishReasonStop, nil
		}
		return sc.writer(p)
	}}
	d := scriptTestDigest()
	d.Article = "Одна большая история без разделов. Пилот распознавания лиц не дал арестов."
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	script, err := w.Write(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if len(script.Segments) != 3 {
		t.Errorf("segments = %d", len(script.Segments))
	}
	if p := writer.promptsContaining("YOUR PART: the closing"); len(p) != 1 || !strings.Contains(p[0], DailyFraming.MissingOutro) {
		t.Error("closing without an outro must say so")
	}
}

func TestCompleteTextTakesLastPartAndFinish(t *testing.T) {
	llm := &scriptFakeLLM{reply: func(string) (string, genai.FinishReason, error) {
		return "  ответ  ", genai.FinishReasonStop, nil
	}}
	text, finish, err := completeText(context.Background(), llm, "вопрос")
	if err != nil || text != "ответ" || finish != genai.FinishReasonStop {
		t.Errorf("got %q %q %v", text, finish, err)
	}
	empty := &scriptFakeLLM{reply: func(string) (string, genai.FinishReason, error) { return " ", "", nil }}
	if _, _, err := completeText(context.Background(), empty, "вопрос"); err == nil {
		t.Error("blank answer accepted")
	}
}

// A rewrite refused for a speech gate is sent back with the reason: without
// it round 2 repeated the same prompt and got the same «С У З Е».
func TestFixRoundTwoHearsWhyARewriteWasRefused(t *testing.T) {
	var prompts []string
	writer := &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		prompts = append(prompts, p)
		n := scriptLineOf(p, "openSUSE")
		if len(prompts) == 1 {
			return fmt.Sprintf("%d|Опен С У З Е и Федора отсеяли из-за привязки к С У З Е.", n), genai.FinishReasonStop, nil
		}
		return fmt.Sprintf("%d|Опен Сузе и Федору отсеяли из-за привязки к Сузе.", n), genai.FinishReasonStop, nil
	}}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	segs := []Segment{{Turns: []Turn{
		{0, "Дальше про Нидерланды и их суверенный стек."},
		{1, "openSUSE и Fedora отсеяли из-за привязки к SUSE."},
	}}}
	probs := collectProblems(segs, nil)
	var st WriteStats
	segs = w.fixScript(context.Background(), "источник", newEpisodeNames(nil), segs, probs, &st)
	if len(prompts) != 2 {
		t.Fatalf("fix calls = %d", len(prompts))
	}
	if strings.Contains(prompts[0], "was refused") ||
		!strings.Contains(prompts[1], "your previous rewrite «Опен С У З Е и Федора отсеяли из-за привязки к С У З Е.» was refused: an acronym or name written with single Cyrillic letters («С У З Е»)") {
		t.Errorf("round 2 prompt lacks the refusal:\n%s", prompts[1][strings.Index(prompts[1], "LINES TO REWRITE:"):])
	}
	if got := segs[0].Turns[1].Text; got != "Опен Сузе и Федору отсеяли из-за привязки к Сузе." || st.FixApplied != 1 || st.FixRejected != 1 {
		t.Errorf("line = %q, stats %+v", got, st)
	}
}

func TestWriteSegmentRefusesARunawayAnswer(t *testing.T) {
	long := strings.Repeat("A: Это очень длинная реплика, которая повторяется снова и снова без конца.\nB: И ещё одна такая же реплика, которую никто не просил писать.\n", 60)
	attempts := 0
	writer := &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		if strings.Contains(p, "topic 1 of 2") {
			if attempts++; attempts == 1 {
				return long, genai.FinishReasonStop, nil // the first attempt only
			}
		}
		sc := &scriptScenario{judgeCalls: map[string]int{}, section1Calls: 1}
		return sc.writer(p)
	}}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	_, st, err := w.WriteWithStats(context.Background(), scriptTestDigest())
	if err != nil {
		t.Fatal(err)
	}
	if st.Regenerated != 1 || st.Runes > 3000 {
		t.Errorf("a runaway segment must be regenerated: %+v", st)
	}

	// Still too long after the retry: an error, not "the best we have".
	writer = &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		if strings.Contains(p, "topic 1 of 2") {
			return long, genai.FinishReasonStop, nil
		}
		sc := &scriptScenario{judgeCalls: map[string]int{}}
		return sc.writer(p)
	}}
	w = NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	if _, _, err := w.WriteWithStats(context.Background(), scriptTestDigest()); err == nil || !strings.Contains(err.Error(), "ceiling") {
		t.Errorf("err = %v", err)
	}
}

// Leaked planning text parses into turns but fails the gates nearly
// everywhere (the GLM fallback: 88 of 92 turns): no episode is made of it.
func TestWriteRefusesAScriptThatIsMostlyGateFailures(t *testing.T) {
	garbage := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "%s: greeting, then the intro (two short turns, A speaks first) number %d.\n", []string{"A", "B"}[i%2], i)
		}
		return b.String()
	}
	writer := &scriptFakeLLM{name: "writer", reply: func(p string) (string, genai.FinishReason, error) {
		if strings.HasPrefix(p, "Below is part of the script") {
			return "", "", errors.New("fixer down")
		}
		return garbage(12), genai.FinishReasonStop, nil
	}}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	_, st, err := w.WriteWithStats(context.Background(), scriptTestDigest())
	if err == nil || !strings.Contains(err.Error(), "still fail a speech gate") {
		t.Errorf("err = %v, stats %+v", err, st)
	}
}

func TestWithRefusal(t *testing.T) {
	ps := []lineProblem{{msg: "contains Latin letters (Enterprise)"}}
	cases := []struct{ reason, rewrite, want string }{
		{"content lost (kept 0.57)", "Дотс доступны на корпоративном тарифе.", "it dropped part of the line"},
		{"collapsed (10 of 80 runes)", "Коротко.", "it dropped part of the line"},
		{"grew (400 runes from 40)", "Очень длинно.", "much longer"},
		{"unchanged", "То же самое.", "did not change"},
		{rejectGatesPrefix + gateLetters, "Опен С У З Е и Федора.", "single Cyrillic letters"},
	}
	for _, tc := range cases {
		got := withRefusal(ps, tc.rewrite, tc.reason)
		if len(got) != 2 || got[0] != ps[0] || !strings.Contains(got[1].msg, "your previous rewrite «"+tc.rewrite+"» was refused: ") ||
			!strings.Contains(got[1].msg, tc.want) || got[1].quote != "" {
			t.Errorf("%s: %+v", tc.reason, got)
		}
	}
	if got := withRefusal(ps, " ", "missing"); len(got) != 1 {
		t.Errorf("a missing rewrite has nothing to refuse: %+v", got)
	}
}
