package podcast

import "testing"

func TestBrandReplacer(t *testing.T) {
	cases := []struct {
		in, want string
		n        int
	}{
		{"OpenAI и Anthropic спорят.", "Опен Эй Ай и Антропик спорят.", 2},
		{"Google официально хоронит ChromeOS ради Googlebook OS.", "Гугл официально хоронит Хром О Эс ради Googlebook OS.", 2},
		{"с iOS 26 на macOS, openSUSE и SUSE, Chromebooks", "с Ай О Эс 26 на Мак О Эс, Опен Сузе и Сузе, Хромбуки", 5},
		{"Chromebook и Chrome, а ещё IBM на HN", "Хромбук и Хром, а ещё Ай Би Эм на Хакер Ньюс", 4},
		{"Muse работает на Linux-VM.", "Muse работает на Линукс-VM.", 1},
		{"Qwen, MongoDB и H100 в одном предложении.", "Квен, Монго Ди Би и Эйч сто в одном предложении.", 3},
		{"Читатели на Hacker News спорят.", "Читатели на Хакер Ньюс спорят.", 1},
		{"Rust, rust и Trust.", "Раст, rust и Trust.", 1},
		{"PostgreSQL или Postgres, всё равно Postgres.", "Постгрес или Постгрес, всё равно Постгрес.", 3},
		{"NVIDIA и Nvidia", "Энвидиа и Энвидиа", 2},
		{"Nvidia2 и xGoogle не трогаем.", "Nvidia2 и xGoogle не трогаем.", 0},
		{"ГПТ Спейс и АПИ", "ГПТ Спейс и АПИ", 0}, // article mode leaves Cyrillic alone
	}
	for _, tc := range cases {
		got, n := articleBrands.Replace(tc.in)
		if got != tc.want || n != tc.n {
			t.Errorf("articleBrands.Replace(%q) = %q,%d want %q,%d", tc.in, got, n, tc.want, tc.n)
		}
	}
}

func TestScriptBrandsFixCyrillicAcronyms(t *testing.T) {
	got, n := scriptBrands.Replace("Агенты работают через ГПТ Спейс и АПИ, а не ГПТшку.")
	if want := "Агенты работают через GPT Спейс и API, а не ГПТшку."; got != want || n != 2 {
		t.Errorf("got %q,%d want %q", got, n, want)
	}
	if v := hardViolations(got); len(v) != 0 {
		t.Errorf("mapped text fails gates: %v", v)
	}
	// Seen in the live run on the real 2026-09-29-2 digest.
	got, n = scriptBrands.Replace("Модели Джи Пи Ти шесть Сол, а самый дешёвый Дисиженс Эй Пи Ай и джи-пи-ти.")
	if want := "Модели GPT шесть Сол, а самый дешёвый Дисиженс API и GPT."; got != want || n != 3 {
		t.Errorf("got %q,%d want %q", got, n, want)
	}
}

func TestBrandDictionaryIsCyrillic(t *testing.T) {
	for _, e := range brandDictionary {
		for _, l := range disallowedLatin(e.spoken) {
			t.Errorf("%v → %q still has Latin %q", e.variants, e.spoken, l)
		}
		if v := hardViolations(e.spoken + " это название."); len(v) > 0 {
			t.Errorf("%q fails gates: %v", e.spoken, v)
		}
	}
}

func TestBrandReplacerWithGlossary(t *testing.T) {
	glossary := []brandEntry{
		{"Muse", "Мьюз"},
		{"Google", "Гугол"}, // the dictionary wins
		{"Googlebook OS", "Гуглбук О Эс"},
		{"Golden Gate", "Голден Гейт"},
	}
	r := newBrandReplacerWith(glossary, false)
	got, n := r.Replace("Muse от Meta, Google и Googlebook OS, macOS Golden Gate.")
	if want := "Мьюз от Мета, Гугл и Гуглбук О Эс, Мак О Эс Голден Гейт."; got != want || n != 6 {
		t.Errorf("got %q,%d want %q", got, n, want)
	}
	// The script replacer keeps the Cyrillic acronym fixes.
	got, _ = newBrandReplacerWith(glossary, true).Replace("Muse работает через АПИ.")
	if want := "Мьюз работает через API."; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestSpellAcronymVersions(t *testing.T) {
	cases := []struct {
		in, want string
		n        int
	}{
		{"Модели GPT-6 Сол и Луна против GPT-5.6.", "Модели GPT шесть Сол и Луна против GPT пять точка шесть.", 2},
		{"Анонс GPT-6. Потом USB 3 и GPT 5.05, GPT-12.", "Анонс GPT шесть. Потом USB три и GPT пять точка ноль пять, GPT двенадцать.", 4},
		{"Через API 21 раз, GPT-99", "Через API двадцать один раз, GPT девяносто девять", 2},
		// Not a version: glued letters, a year, a longer number, another name.
		{"GPT-4o, API 2026, GPT-123, H100 и Опус 5.5.", "GPT-4o, API 2026, GPT-123, H100 и Опус 5.5.", 0},
	}
	for _, tc := range cases {
		got, n := spellAcronymVersions(tc.in)
		if got != tc.want || n != tc.n {
			t.Errorf("spellAcronymVersions(%q) = %q,%d want %q,%d", tc.in, got, n, tc.want, tc.n)
		}
	}
	if v := hardViolations("Модели GPT шесть Сол и GPT пять точка шесть вышли."); len(v) > 0 {
		t.Errorf("spelled versions fail %v", v)
	}
}
