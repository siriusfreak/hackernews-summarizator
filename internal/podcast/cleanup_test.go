package podcast

import (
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
}
