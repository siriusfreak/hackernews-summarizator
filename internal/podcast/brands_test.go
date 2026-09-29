package podcast

import "testing"

func TestBrandReplacer(t *testing.T) {
	cases := []struct {
		in, want string
		n        int
	}{
		{"OpenAI и Anthropic спорят.", "Опен Эй Ай и Антропик спорят.", 2},
		{"Google официально хоронит ChromeOS ради Googlebook OS.", "Гугл официально хоронит ChromeOS ради Googlebook OS.", 1},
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
