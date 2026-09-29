package podcast

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestForSpeech(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain text untouched", "Это обычная реплика, ничего лишнего.", "Это обычная реплика, ничего лишнего."},
		{"combining accent and invisibles", "За\u0301мок\u00ad стоит\u200b на\ufeff горе.", "Замок стоит на горе."},
		{"decomposed ё and й", "Все\u0308 уже решено, мои\u0306 друг.", "Всё уже решено, мой друг."},
		{"newlines and tabs", "Первая строка\nвторая\tстрока.", "Первая строка вторая строка."},
		{"generic labels", "Ведущая: Привет всем.", "Привет всем."},
		{"bold label", "**Ведущий:** Привет всем.", "Привет всем."},
		{"A/B label", "B: А это ответ.", "А это ответ."},
		{"content label kept", "Возражение: запрещать нужно не инструмент.", "Возражение: запрещать нужно не инструмент."},
		{"heading", "## Заголовок темы", "Заголовок темы"},
		{"bullets per line", "- первый пункт\n* второй пункт\n• третий", "первый пункт второй пункт третий"},
		{"numbering", "1. Первое. 2) Второе.", "Первое. 2 Второе."},
		{"markdown link", "Читайте [в блоге](https://example.com/post) компании.", "Читайте в блоге компании."},
		{"bold italic backticks", "Это **очень** *важно* и `код` тоже, __да__.", "Это очень важно и код тоже, да."},
		{"underscore wrap", "Это _курсив_ здесь.", "Это курсив здесь."},
		{"stage directions", "Ну да (смеётся), конечно *вздыхает* и [пауза] дальше.", "Ну да, конечно и дальше."},
		{"brackets without stage words", "Это [примечание редактора] важно.", "Это важно."},
		{"ssml tags", "Подождите<break time=\"1s\"/> секунду.", "Подождите секунду."},
		{"urls", "Смотрите https://example.com/a?b=c и www.site.org сейчас.", "Смотрите и сейчас."},
		{"emoji and arrows", "Отлично🚀 идём → дальше ✅.", "Отлично идём дальше."},
		{"hash and at", "Это #тренд от @автора.", "Это тренд от автора."},
		{"contractions", "Это, т. е. подписка, и т.д. Потом и т. п.", "Это, то есть подписка, и так далее. Потом и тому подобное."},
		{"contraction keeps a following name", "Т. е. Гугл снова первый.", "То есть Гугл снова первый."},
		{"more contractions", "Так как т.к. дорого, в т. ч. и др. вещи.", "Так как так как дорого, в том числе и другие вещи."},
		{"slash and ampersand", "Вход/выход и Рога & Копыта.", "Вход или выход и Рога и Копыта."},
		{"stray symbols", "Сумма = итог ~ примерно | ровно.", "Сумма итог примерно ровно."},
		{"quotes", "Он сказал \"да\" и “нет”, а «может» осталось.", "Он сказал да и нет, а «может» осталось."},
		{"ellipsis", "Ну... посмотрим.", "Ну… посмотрим."},
		{"spaced dash", "Модель дешевле — но хуже.", "Модель дешевле, но хуже."},
		{"en dash and hyphen spaced", "Кошка – собака - мышь.", "Кошка, собака, мышь."},
		{"number range keeps its hyphen", "Это стоит двадцать - тридцать долларов.", "Это стоит двадцать-тридцать долларов."},
		{"unspaced hyphen untouched", "Дата-центр работает по-настоящему.", "Дата-центр работает по-настоящему."},
		{"leading dash", "— Да, это так.", "Да, это так."},
		{"parenthetical", "Модель (новая) вышла.", "Модель, новая, вышла."},
		{"parenthetical before period", "Вышла новая модель (дешёвая).", "Вышла новая модель, дешёвая."},
		{"punctuation runs", "Правда?! Ого!! Да??", "Правда? Ого! Да?"},
		{"comma tidy", "Раз ,, два , .", "Раз, два."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ForSpeech(tc.in)
			if got != tc.want {
				t.Errorf("ForSpeech(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
			if again := ForSpeech(got); again != got {
				t.Errorf("not idempotent: %q → %q", got, again)
			}
		})
	}
}

func TestForSpeechIdempotentOnScriptLines(t *testing.T) {
	for _, line := range []string{
		"Опен Эй Ай выпустила модель «GPT шесть точка один Сол» — она дешевле (примерно в пять раз).",
		"То есть нулевые аресты и одно срабатывание — это не результат, а особенность дизайна теста, да?",
		"Ну... и т. д.! Да?! (смеётся) #тег @кто-то https://x.y/z",
		"   ",
		"",
	} {
		once := ForSpeech(line)
		if twice := ForSpeech(once); twice != once {
			t.Errorf("ForSpeech not idempotent:\n1: %q\n2: %q", once, twice)
		}
	}
}

func TestSentences(t *testing.T) {
	got := Sentences("Первое предложение.  Второе!\nТретье? «Цитата!» И последнее…")
	want := []string{"Первое предложение.", "Второе!", "Третье?", "«Цитата!»", "И последнее…"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
	if len(Sentences("  ")) != 0 {
		t.Error("blank text has sentences")
	}
}

func TestChunksBasics(t *testing.T) {
	if got := Chunks("", 600); got != nil {
		t.Errorf("empty: %q", got)
	}
	if got := Chunks("Короткая реплика.", 600); len(got) != 1 || got[0] != "Короткая реплика." {
		t.Errorf("short: %q", got)
	}
	// A leading interjection is merged into what follows, not sent alone.
	long := strings.Repeat("Это довольно длинное предложение про подписки и лимиты. ", 7)
	got := Chunks("Да, конечно. "+long, 600)
	for _, c := range got {
		if utf8.RuneCountInString(c) < chunkMinRunes {
			t.Errorf("short chunk %q in %q", c, got)
		}
	}
	// One huge sentence is split at commas, never mid-word.
	sentence := strings.Repeat("слово слово слово, ", 60) + "конец."
	for _, c := range Chunks(sentence, 600) {
		if n := utf8.RuneCountInString(c); n > ChunkTargetRunes {
			t.Errorf("chunk of %d runes over target: %q", n, c)
		}
		if !strings.HasSuffix(c, ",") && !strings.HasSuffix(c, ".") {
			t.Errorf("chunk not cut at a clause boundary: %q", c)
		}
	}
	// No clause boundary at all: split between words.
	for _, c := range Chunks(strings.Repeat("слово ", 200), 100) {
		if utf8.RuneCountInString(c) > 100 {
			t.Errorf("chunk over max: %q", c)
		}
	}
	// A single word longer than the limit is kept whole.
	w := strings.Repeat("а", 50)
	if got := Chunks(w, 20); len(got) != 1 || got[0] != w {
		t.Errorf("long word: %q", got)
	}
}

// TestChunksProperties checks the contract on random turns: the words survive
// in order, pieces respect the ceiling, none is empty, and a short piece is
// left alone only when no neighbour can take it.
func TestChunksProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	words := []string{"да", "это", "модель", "подписка", "дешевле", "Опен", "Эй", "Ай", "лимиты", "урезали",
		"камеры", "никого", "не", "нашли", "восемьсот", "девяносто", "девять", "долларов", "по-настоящему",
		"очень-очень-длинное-составное-слово-без-пробелов"}
	punct := []string{"", "", "", "", ",", ";", ":", ".", "!", "?", "…", ".»"}
	for iter := 0; iter < 2000; iter++ {
		var b strings.Builder
		n := 1 + rng.Intn(160)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString([]string{" ", " ", "  ", "\n", "\t"}[rng.Intn(5)])
			}
			b.WriteString(words[rng.Intn(len(words))])
			b.WriteString(punct[rng.Intn(len(punct))])
		}
		text := b.String()
		maxRunes := 60 + rng.Intn(700)
		chunks := Chunks(text, maxRunes)

		if got, want := strings.Join(chunks, " "), strings.Join(strings.Fields(text), " "); got != want {
			t.Fatalf("words changed (max %d):\n got %q\nwant %q", maxRunes, got, want)
		}
		for i, c := range chunks {
			n := utf8.RuneCountInString(c)
			if strings.TrimSpace(c) == "" || c != strings.TrimSpace(c) {
				t.Fatalf("empty or padded chunk %q", c)
			}
			if n > maxRunes && strings.Contains(c, " ") {
				t.Fatalf("chunk of %d runes over max %d: %q", n, maxRunes, c)
			}
			if n < chunkMinRunes && len(chunks) > 1 {
				fitsNext := i+1 < len(chunks) && n+1+utf8.RuneCountInString(chunks[i+1]) <= maxRunes
				fitsPrev := i > 0 && utf8.RuneCountInString(chunks[i-1])+1+n <= maxRunes
				if fitsNext || fitsPrev {
					t.Fatalf("short chunk %q could have been merged (max %d): %q", c, maxRunes, chunks)
				}
			}
		}
	}
}
