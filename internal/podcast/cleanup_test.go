package podcast

import (
	"slices"
	"strings"
	"testing"
)

func TestTrimOpeners(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Именно. Поэтому они и продлили пилот.", "Поэтому они и продлили пилот."},
		{"Да, именно так. Это ключевой момент истории.", "Это ключевой момент истории."},
		{"Совершенно верно! Камеры работали всего пару часов.", "Камеры работали всего пару часов."},
		{"Итак, начнём с подписок и лимитов.", "Начнём с подписок и лимитов."},
		{"Ну что ж, перейдём к последней истории.", "Перейдём к последней истории."},
		{"Хм, звучит как очень странная логика.", "Звучит как очень странная логика."},
		{"Именно. Ну что ж, едем дальше по списку.", "Едем дальше по списку."},
		// Too short after the trim: keep the original.
		{"Именно. Да, да.", "Именно. Да, да."},
		// Agreement not as a standalone sentence stays.
		{"Именно поэтому они и продлили пилот.", "Именно поэтому они и продлили пилот."},
		{"Точно подмечено, это главное.", "Точно подмечено, это главное."},
		{"Именно.", "Именно."},
	}
	for _, tc := range cases {
		got, changed := trimOpeners(tc.in)
		if got != tc.want || changed != (tc.in != tc.want) {
			t.Errorf("trimOpeners(%q) = %q,%v want %q", tc.in, got, changed, tc.want)
		}
	}
}

func TestMarkConfirmation(t *testing.T) {
	cases := []struct{ in, want string }{
		{"То есть подписка подешевела?", "То есть подписка подешевела, да?"},
		{"Хорошо. Получается, они просто урезали лимиты?", "Хорошо. Получается, они просто урезали лимиты, да?"},
		{"Значит, ничего не изменилось?", "Значит, ничего не изменилось, да?"},
		{"Выходит?", "Выходит, да?"},
		// Already marked.
		{"То есть подписка подешевела, да?", "То есть подписка подешевела, да?"},
		{"То есть это правда ли так?", "То есть это правда ли так?"},
		{"То есть подешевела? А лимиты урезали, да?", "То есть подешевела? А лимиты урезали, да?"},
		// Not a confirmation opener.
		{"Они быстро отреагировали?", "Они быстро отреагировали?"},
		{"Значительно дешевле?", "Значительно дешевле?"},
		// Only the first one in a turn.
		{"То есть дешевле? Получается, хуже?", "То есть дешевле, да? Получается, хуже?"},
	}
	for _, tc := range cases {
		got, _ := markConfirmation(tc.in)
		if got != tc.want {
			t.Errorf("markConfirmation(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStripHostLabel(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Марина: Привет всем.", "Привет всем."},
		{"олег: Привет.", "Привет."},
		{"A: B: Двойная метка.", "Двойная метка."},
		{"Возражение: запрещать нужно не инструмент.", "Возражение: запрещать нужно не инструмент."},
		{"Экономическое: пятьдесят лет назад дома были больше.", "Экономическое: пятьдесят лет назад дома были больше."},
		{"Без метки вообще.", "Без метки вообще."},
	}
	for _, tc := range cases {
		if got := stripHostLabel(tc.in, scriptTestNames); got != tc.want {
			t.Errorf("stripHostLabel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestQuoteInText(t *testing.T) {
	line := "Время дома с двухтысячных выросло, а всплеск фитнеса это соло-занятия."
	cases := []struct {
		quote string
		want  bool
	}{
		{"Время дома с двухтысячных выросло", true},
		{"время  дома с ДВУХТЫСЯЧНЫХ выросло.", true},
		{"«всплеск фитнеса»", true},
		{"время дома выросло с двухтысячных годов", true}, // 4 of 5 long words
		{"по данным Гартнера", false},
		{"", false},
		{"с", false},
	}
	for _, tc := range cases {
		if got := quoteInText(tc.quote, line); got != tc.want {
			t.Errorf("quoteInText(%q) = %v, want %v", tc.quote, got, tc.want)
		}
	}
	if !quoteInText("ещё", "Это ещё не всё.") || !quoteInText("еще не все", "Это ещё не всё.") {
		t.Error("ё and е must match")
	}
}

func TestDropSentenceWith(t *testing.T) {
	text := "Это важно. По данным Гартнера, сорок процентов компаний уже перешли. Посмотрим, что будет."
	out, ok, empty := dropSentenceWith(text, "По данным Гартнера, сорок процентов")
	if !ok || empty || out != "Это важно. Посмотрим, что будет." {
		t.Errorf("exact: %q %v %v", out, ok, empty)
	}
	out, ok, _ = dropSentenceWith(text, "сорок процентов компаний перешли по данным Гартнера")
	if !ok || out != "Это важно. Посмотрим, что будет." {
		t.Errorf("fuzzy: %q %v", out, ok)
	}
	if _, ok, _ := dropSentenceWith(text, "совсем другая цитата"); ok {
		t.Error("unrelated quote dropped something")
	}
	if out, ok, empty := dropSentenceWith("По данным Гартнера, всё плохо.", "по данным Гартнера"); !ok || !empty || out != "" {
		t.Errorf("whole turn: %q %v %v", out, ok, empty)
	}
}

func TestContentPreservedAndRejectRewrite(t *testing.T) {
	old := "Опен Эй Ай выпустила дешёвую модель, которая стоит вдвое меньше прошлой версии и работает через API, но лимиты подписки урезали."
	quote := []lineProblem{{msg: "unsupported number", quote: "вдвое меньше прошлой версии"}}

	if got := fixContentKept(old, old, []string{quote[0].quote}); got != 1 {
		t.Errorf("identical text preserved = %v", got)
	}
	if got := fixContentKept("Короткая реплика тут.", "Совсем другое.", nil); got != 1 {
		t.Errorf("short turns are free to change, got %v", got)
	}

	good := "Опен Эй Ай выпустила дешёвую модель, которая стоит заметно меньше и работает через API, но лимиты подписки урезали."
	if r := rejectRewrite(old, good, quote); r != "" {
		t.Errorf("good rewrite rejected: %s", r)
	}
	collapsed := "Модель стала дешевле."
	if r := rejectRewrite(old, collapsed, quote); !strings.HasPrefix(r, "collapsed") {
		t.Errorf("collapsed rewrite: %q", r)
	}
	lost := "Компания показала новинку для разработчиков, и ценовая политика на рынке снова заметно поменялась в целом."
	if r := rejectRewrite(old, lost, quote); !strings.HasPrefix(r, "content lost") {
		t.Errorf("content-lost rewrite: %q", r)
	}
	if r := rejectRewrite(old, "Модель стоит 10 долларов и работает через API, лимиты урезали.", quote); !strings.HasPrefix(r, "fails speech gates") {
		t.Errorf("gate-failing rewrite: %q", r)
	}
	if r := rejectRewrite(old, old, quote); r != "unchanged" {
		t.Errorf("unchanged fact rewrite: %q", r)
	}
	// A speech-rule fix may legitimately keep most words.
	gate := []lineProblem{{msg: "contains digits"}}
	if r := rejectRewrite("Это стоило 20 долларов в месяц для всех.", "Это стоило двадцать долларов в месяц для всех.", gate); r != "" {
		t.Errorf("digit fix rejected: %s", r)
	}
	// A transcription changes every Latin stem: they are what the gate asked
	// to change, not lost content (this was «content lost (kept 0.33)»).
	latin := []lineProblem{{msg: gateMessage(gateLatin, "Bartender")}}
	rundown := "Новый релиз сломал Bartender, Sane Bar, Hidden Bar, Ice и Dozer в macOS Tahoe."
	if r := rejectRewrite(rundown, "Новый релиз сломал Бартендер, Сейн Бар, Хидден Бар, Айс и Дозер в Мак О Эс Тахо.", latin); r != "" {
		t.Errorf("transcription rejected: %s", r)
	}
	if r := rejectRewrite("Переход с iOS 26 на iOS 27 в Xcode и SwiftUI ломает старые проекты.",
		"Переход с Ай О Эс двадцать шесть на двадцать семь в Икскоде и Свифт Ю Ай ломает старые проекты.", latin); r != "" {
		t.Errorf("transcription rejected: %s", r)
	}
	// Dropping the Cyrillic content is still refused.
	long := "Новый релиз сломал Bartender и Sane Bar, встроенная пипетка вешает систему, камера крашит панель."
	if r := rejectRewrite(long, "Новый релиз сломал Бартендер и Сейн Бар, встроенная пипетка вешает систему, камера крашит панель.", latin); r != "" {
		t.Errorf("transcription rejected: %s", r)
	}
	if r := rejectRewrite(long, "Бартендер и Сейн Бар теперь работают, пишут пользователи на форуме поддержки.", latin); !strings.HasPrefix(r, "content lost") {
		t.Errorf("lost content accepted: %q", r)
	}
	// A runaway rewrite is refused.
	if r := rejectRewrite("Пока, Олег.", "Пока, Олег. "+strings.Repeat("И ещё одно соображение напоследок. ", 5), []lineProblem{{msg: "too short"}}); !strings.HasPrefix(r, "grew") {
		t.Errorf("runaway rewrite: %q", r)
	}
}

func TestFixSignoffCadence(t *testing.T) {
	cases := []struct {
		in, farewell, want string
	}{
		// The real 2026-09-29-2 evening episode.
		{"Спасибо, что слушали нас сегодня, и до встречи через неделю.", "до завтрашнего утра",
			"Спасибо, что слушали нас сегодня, и до завтрашнего утра."},
		{"Пока, Марина, до встречи через неделю.", "до завтрашнего утра", "Пока, Марина, до завтрашнего утра."},
		// «До завтра» on a morning episode (a research run).
		{"До завтра, Олег.", "до вечера", "До вечера, Олег."},
		{"Всем спасибо и увидимся на следующей неделе!", "до вечера", "Всем спасибо и до вечера!"},
		// Already right.
		{"Пока, Олег, до вечера.", "до вечера", "Пока, Олег, до вечера."},
		{"Спасибо, что слушали, и до завтрашнего утра.", "до завтрашнего утра", "Спасибо, что слушали, и до завтрашнего утра."},
		// Not a goodbye: a deadline stays a deadline.
		{"Решение суда ожидается на следующей неделе.", "до вечера", "Решение суда ожидается на следующей неделе."},
		{"Блок обещали снять до завтра.", "до вечера", "Блок обещали снять до завтра."},
		{"Спасибо, что напомнила: блок снимут до завтрашнего утра.", "до вечера", "Спасибо, что напомнила: блок снимут до завтрашнего утра."},
		// «до завтра» must not fire inside «до завтрашнего», nor «до утра» inside «до утраты».
		{"Пока, и до завтрашнего вечера.", "до вечера", "Пока, и до вечера."},
		{"Спасибо, это грозит до утраты данных.", "до вечера", "Спасибо, это грозит до утраты данных."},
		// A framing without a farewell changes nothing.
		{"Пока, Марина, до встречи через неделю.", "", "Пока, Марина, до встречи через неделю."},
	}
	for _, tc := range cases {
		got, n := fixSignoffCadence(tc.in, tc.farewell)
		if got != tc.want || (n > 0) != (tc.in != tc.want) {
			t.Errorf("fixSignoffCadence(%q, %q) = %q,%d want %q", tc.in, tc.farewell, got, n, tc.want)
		}
	}
}

func TestExtendBareGoodbye(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Пока, Олег.", "Пока, Олег, до вечера."},
		{"Пока, Марина.", "Пока, Марина, до вечера."},
		{"Спасибо, Марина.", "Спасибо, Марина, до вечера."},
		{"Пока, Олег!", "Пока, Олег, до вечера!"},
		{"Счастливо, олег.", "Счастливо, олег, до вечера."},
		{"Всем пока!", "Всем пока, до вечера!"},
		{"Пока.", "Пока, до вечера."},
		// Already passes the gate: extending would say goodbye twice.
		{"До встречи, Олег.", "До встречи, Олег."},
		{"До свидания, Марина.", "До свидания, Марина."},
		{"Пока, Олег, до вечера.", "Пока, Олег, до вечера."},
		// Not a host, not a goodbye.
		{"Пока, Вася.", "Пока, Вася."},
		{"Да, конечно.", "Да, конечно."},
	}
	for _, tc := range cases {
		got, ok := extendBareGoodbye(tc.in, scriptTestNames, "до вечера")
		if got != tc.want || ok != (tc.in != tc.want) {
			t.Errorf("extendBareGoodbye(%q) = %q,%v want %q", tc.in, got, ok, tc.want)
		}
		if ok && len(hardViolations(got)) > 0 {
			t.Errorf("%q still fails %v", got, hardViolations(got))
		}
	}
	if got, ok := extendBareGoodbye("Пока, Олег.", scriptTestNames, ""); ok || got != "Пока, Олег." {
		t.Errorf("no farewell: %q", got)
	}
}

func TestFixHostGender(t *testing.T) {
	cases := []struct {
		in   string
		host int
		want string
	}{
		// The implementation run: Марина (A) in the masculine.
		{"Согласен, если выпустят, это будет честнее.", 0, "Согласна, если выпустят, это будет честнее."},
		{"Я не уверен, что это сработает.", 0, "Я не уверена, что это сработает."},
		{"Честно, я понял это только сейчас, и я рад.", 0, "Честно, я поняла это только сейчас, и я рада."},
		{"Согласна, звучит разумно для всех.", 1, "Согласен, звучит разумно для всех."},
		{"Я бы согласилась, но есть нюанс.", 1, "Я бы согласился, но есть нюанс."},
		{"Я удивлён, что никто не заметил.", 0, "Я удивлена, что никто не заметил."},
		// Already right, or about the other host.
		{"Согласна, звучит разумно для всех.", 0, "Согласна, звучит разумно для всех."},
		{"Согласен ли ты с этим, Олег?", 0, "Согласен ли ты с этим, Олег?"},
		{"Олег, ты уверен, что это так?", 0, "Олег, ты уверен, что это так?"},
		{"Я радуюсь, что это закончилось.", 0, "Я радуюсь, что это закончилось."},
		{"Он понял это раньше всех.", 0, "Он понял это раньше всех."},
	}
	for _, tc := range cases {
		got, ok := fixHostGender(tc.in, tc.host)
		if got != tc.want || ok != (tc.in != tc.want) {
			t.Errorf("fixHostGender(%q, %d) = %q,%v want %q", tc.in, tc.host, got, ok, tc.want)
		}
	}
}

// The sign-off rules reach only the last turns: the «what comes next» turns
// before them may carry a sourced date.
func TestCleanupSignoffScope(t *testing.T) {
	w := NewWriter(nil, nil, scriptTestShow, "Russian", scriptTestLogger())
	segs := []Segment{
		{Turns: []Turn{{0, "Сегодня про суды и сроки, и это важная тема."}, {1, "Давай начнём, время идёт быстро."}}},
		{Turns: []Turn{
			// Out of reach, though it reads like a goodbye.
			{0, "Решение суда ожидается на следующей неделе, и до встречи через неделю."},
			{1, "Тогда подождём и посмотрим, что они скажут."},
			{0, "Текст выпуска со ссылками есть на сайте и в нашем телеграм-канале."},
			{1, "Спасибо, что слушали, и до встречи через неделю."},
			{0, "Пока, Олег, до встречи через неделю."},
		}},
	}
	var st WriteStats
	w.cleanup(segs, scriptTestNames, newEpisodeNames(nil), "до вечера", &st)
	last := segs[1].Turns
	if last[0].Text != "Решение суда ожидается на следующей неделе, и до встречи через неделю." {
		t.Errorf("a turn before the sign-off changed: %q", last[0].Text)
	}
	if last[3].Text != "Спасибо, что слушали, и до вечера." || last[4].Text != "Пока, Олег, до вечера." {
		t.Errorf("sign-off = %q / %q", last[3].Text, last[4].Text)
	}
	if st.FarewellsFixed != 2 {
		t.Errorf("farewells fixed = %d", st.FarewellsFixed)
	}
}

func TestDropListenerThanks(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		// The observed second goodbyes (phase-2 E2E, research_49883471, the
		// 2026-09-29 daily).
		{"Спасибо, что слушали, и до следующего выпуска, Марина.", "До следующего выпуска, Марина.", true},
		{"Спасибо, что слушали, и до следующего выпуска, Олег.", "До следующего выпуска, Олег.", true},
		{"Спасибо, что слушали, и до вечера, Марина. Увидимся.", "До вечера, Марина. Увидимся.", true},
		{"И тебе спасибо, Олег. Спасибо, что слушали нас сегодня, до вечера.", "И тебе спасибо, Олег. До вечера.", true},
		{"Олег, спасибо, что слушали нас, до встречи в следующем выпуске.", "Олег, до встречи в следующем выпуске.", true},
		{"Текст разбора на сайте, спасибо, что слушали.", "Текст разбора на сайте.", true},
		// Nothing to remove, or nothing would be left.
		{"Было интересно, Олег, до следующего выпуска.", "Было интересно, Олег, до следующего выпуска.", false},
		{"Спасибо, что слушали.", "Спасибо, что слушали.", false},
		{"Спасибо, что слушали, пока.", "Спасибо, что слушали, пока.", false},
		// Not the thanks to the listeners.
		{"Спасибо, что выслушали меня, Марина, до вечера.", "Спасибо, что выслушали меня, Марина, до вечера.", false},
	}
	for _, tc := range cases {
		got, ok := dropListenerThanks(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%q: got %q %v, want %q %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// Only a sign-off turn after the first thanks loses them: a single thanks,
// a «спасибо» before the sign-off and the first thanks itself stay.
func TestDedupeListenerThanks(t *testing.T) {
	w := NewWriter(&scriptFakeLLM{}, nil, scriptTestShow, "Russian", scriptTestLogger())
	closing := func(turns ...string) []Segment {
		seg := Segment{}
		for i, text := range turns {
			seg.Turns = append(seg.Turns, Turn{Host: i % 2, Text: text})
		}
		return []Segment{{Turns: []Turn{{Text: "Спасибо, что слушали, это из первой темы."}}}, seg}
	}
	texts := func(segs []Segment) []string {
		var out []string
		for _, s := range segs {
			for _, t := range s.Turns {
				out = append(out, t.Text)
			}
		}
		return out
	}
	cases := []struct {
		name string
		in   []string
		want []string
		n    int
	}{
		{
			name: "the phase-2 E2E ending",
			in: []string{"Марина, текст разбора со ссылками на источники есть на сайте, так?",
				"Да, всё со ссылками на сайте. Спасибо, что слушали, и до следующего выпуска.",
				"Спасибо, что слушали, и до следующего выпуска, Марина."},
			want: []string{"Марина, текст разбора со ссылками на источники есть на сайте, так?",
				"Да, всё со ссылками на сайте. Спасибо, что слушали, и до следующего выпуска.",
				"До следующего выпуска, Марина."},
			n: 1,
		},
		{
			name: "a single thanks is left alone (the 2026-09-29-2 ending)",
			in: []string{"Если список не опубликуют, неопределённость затянется.",
				"Текст выпуска на сайте. Спасибо, что слушали, и до вечера, Олег.",
				"Пока, Марина, до вечера."},
			want: []string{"Если список не опубликуют, неопределённость затянется.",
				"Текст выпуска на сайте. Спасибо, что слушали, и до вечера, Олег.",
				"Пока, Марина, до вечера."},
		},
		{
			name: "thanks outside the last turns do not count",
			in: []string{"Спасибо, что слушали, скажу я заранее.", "Это важная тема.", "Текст на сайте, так?",
				"Да. Спасибо, что слушали, и до вечера.", "Спасибо, что слушали, и до вечера, Марина."},
			want: []string{"Спасибо, что слушали, скажу я заранее.", "Это важная тема.", "Текст на сайте, так?",
				"Да. Спасибо, что слушали, и до вечера.", "До вечера, Марина."},
			n: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segs := closing(tc.in...)
			var st WriteStats
			w.dedupeListenerThanks(segs, &st)
			got := texts(segs)[1:]
			if !slices.Equal(got, tc.want) || st.ThanksDeduped != tc.n {
				t.Errorf("got %q (%d removed)\nwant %q (%d)", got, st.ThanksDeduped, tc.want, tc.n)
			}
			if texts(segs)[0] != "Спасибо, что слушали, это из первой темы." {
				t.Error("a turn before the closing segment was changed")
			}
		})
	}
}
