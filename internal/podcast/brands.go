package podcast

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// brandDictionary is the curated Latin → Cyrillic transcription of names the
// writer meets most often, spelled the way Russian engineers say them.
//
// Why a dictionary and not the prompt alone: Latin names are heard correctly
// 64% of the time vs 93% in Cyrillic, yet the writer still left or mangled
// some of them in 14 final scripts («Квуен» for Qwen, «Монгодби», «Эш Сто» for
// H100, Cyrillic «ГПТ Спейс»). Applied to the article before prompting, it
// shows the writer the right form; applied to the script afterwards, it
// catches what slipped through. Entries are case-sensitive whole words with
// explicit variants, so an English common noun ("rust", "apple") is never
// touched, and a compound ("Googlebook") is left for the writer. Never add
// generated letter-by-letter names: hyphenated letter spellings scored worse
// (0.49) than leaving the Latin (0.68).
var brandDictionary = []struct {
	variants []string
	spoken   string
}{
	{[]string{"OpenAI", "Open AI"}, "Опен Эй Ай"},
	{[]string{"GitHub", "Github"}, "Гитхаб"},
	{[]string{"Kubernetes", "K8s"}, "Кубернетис"},
	{[]string{"PostgreSQL", "Postgres", "Postgresql"}, "Постгрес"},
	{[]string{"Rust"}, "Раст"},
	{[]string{"SQLite", "Sqlite"}, "Эс Кью Лайт"},
	{[]string{"Nvidia", "NVIDIA", "nVidia"}, "Энвидиа"},
	{[]string{"Python"}, "Питон"},
	{[]string{"Linux"}, "Линукс"},
	{[]string{"Google"}, "Гугл"},
	{[]string{"Microsoft"}, "Майкрософт"},
	{[]string{"Anthropic"}, "Антропик"},
	{[]string{"NASA"}, "НАСА"},
	{[]string{"JSON"}, "джейсон"},
	{[]string{"Qwen"}, "Квен"},
	{[]string{"MongoDB", "Mongo DB"}, "Монго Ди Би"},
	{[]string{"H100"}, "Эйч сто"},
	{[]string{"The Onion"}, "Онион"},
	{[]string{"Hacker News"}, "Хакер Ньюс"},
	{[]string{"Claude"}, "Клод"},
	{[]string{"ChatGPT"}, "Чат GPT"},
	{[]string{"DevDay"}, "Дев Дэй"},
	{[]string{"Tailscale"}, "Тейлскейл"},
	{[]string{"Hetzner"}, "Хетцнер"},
	{[]string{"Starship"}, "Старшип"},
	{[]string{"SpaceX"}, "Спейс Экс"},
	{[]string{"Zig"}, "Зиг"},
	{[]string{"Meta"}, "Мета"},
	{[]string{"Apple"}, "Эппл"},
	{[]string{"Amazon"}, "Амазон"},
	{[]string{"YouTube"}, "Ютуб"},
	{[]string{"Reddit"}, "Реддит"},
	{[]string{"Docker"}, "Докер"},
	{[]string{"Firefox"}, "Файрфокс"},
	{[]string{"Mozilla"}, "Мозилла"},
	{[]string{"Android"}, "Андроид"},
	{[]string{"iPhone"}, "Айфон"},
	{[]string{"Windows"}, "Виндоус"},
	{[]string{"Intel"}, "Интел"},
	{[]string{"Tesla"}, "Тесла"},
	{[]string{"Slack"}, "Слэк"},
	{[]string{"Telegram"}, "Телеграм"},
	{[]string{"Wikipedia"}, "Википедия"},
	{[]string{"Cloudflare"}, "Клаудфлер"},
	{[]string{"DeepSeek"}, "Дипсик"},
	{[]string{"Gemini"}, "Джемини"},
	{[]string{"Codex"}, "Кодекс"},
}

// scriptOnlyBrands fix Cyrillic spellings of the allowlisted acronyms: «ГПТ»
// and «АПИ» are read as Russian syllables, letter names («эй пи ай») are what
// the prompt forbids, while GPT and API read well in Latin (5–6 of 6). The fix
// call still produced «Джи Пи Ти шесть» and «Эй Пи Ай» on the real
// 2026-09-29-2 digest. They apply to the script only.
var scriptOnlyBrands = []struct {
	variants []string
	spoken   string
}{
	{[]string{"ГПТ", "Джи Пи Ти", "джи пи ти", "Джи-Пи-Ти", "джи-пи-ти"}, "GPT"},
	{[]string{"АПИ", "Эй Пи Ай", "эй пи ай", "Эй-Пи-Ай", "эй-пи-ай"}, "API"},
}

type brandEntry struct{ from, to string }

// brandReplacer is a longest-match, whole-word replacer. strings.Replacer
// cannot express word boundaries ("Google" must not fire inside "Googlebook"),
// and Go's regexp has no Unicode \b.
type brandReplacer struct{ entries []brandEntry }

func newBrandReplacer(withScriptOnly bool) brandReplacer {
	var r brandReplacer
	add := func(variants []string, to string) {
		for _, v := range variants {
			r.entries = append(r.entries, brandEntry{v, to})
		}
	}
	for _, e := range brandDictionary {
		add(e.variants, e.spoken)
	}
	if withScriptOnly {
		for _, e := range scriptOnlyBrands {
			add(e.variants, e.spoken)
		}
	}
	// Longest first, so "Hacker News" wins over a shorter entry sharing its start.
	sort.SliceStable(r.entries, func(i, j int) bool { return len(r.entries[i].from) > len(r.entries[j].from) })
	return r
}

var (
	articleBrands = newBrandReplacer(false)
	scriptBrands  = newBrandReplacer(true)
)

// Replace returns text with every dictionary name transcribed, and how many
// names it replaced.
func (br brandReplacer) Replace(text string) (string, int) {
	var b strings.Builder
	n := 0
	prev := rune(-1) // rune before position i; -1 at the start
	for i := 0; i < len(text); {
		if !isBrandWordRune(prev) {
			if e, ok := br.matchAt(text, i); ok {
				b.WriteString(e.to)
				i += len(e.from)
				prev, _ = utf8.DecodeLastRuneInString(e.from)
				n++
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		b.WriteString(text[i : i+size])
		prev = r
		i += size
	}
	return b.String(), n
}

func (br brandReplacer) matchAt(text string, i int) (brandEntry, bool) {
	for _, e := range br.entries {
		if !strings.HasPrefix(text[i:], e.from) {
			continue
		}
		next, _ := utf8.DecodeRuneInString(text[i+len(e.from):])
		if i+len(e.from) < len(text) && isBrandWordRune(next) {
			continue
		}
		return e, true
	}
	return brandEntry{}, false
}

// isBrandWordRune: letters and digits glue a name into a longer word; a hyphen
// or apostrophe does not ("Linux-VM" → "Линукс-VM").
func isBrandWordRune(r rune) bool {
	return r >= 0 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
}
