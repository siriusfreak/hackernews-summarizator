package podcast

import (
	"regexp"
	"sort"
	"strconv"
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
	{[]string{"Hacker News", "HN"}, "Хакер Ньюс"},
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
	// Operating systems and the names around them: on the real 2026-09-29-2
	// digest the fixer wrote «Ай О С», «мак О С», «Никс О С», «Хромбук Ос»
	// (for ChromeOS) and «Опен С У З Е», and whisper heard «А пенсия СУЕ».
	// «О Эс» is how Russian engineers say OS inside a product name; spaced
	// capitalised parts read correctly (Эс Кью Лайт 6 of 6).
	{[]string{"iOS"}, "Ай О Эс"},
	{[]string{"macOS", "MacOS"}, "Мак О Эс"},
	{[]string{"ChromeOS", "Chrome OS"}, "Хром О Эс"},
	{[]string{"Chromebooks"}, "Хромбуки"}, // whole-word match: the plural needs its own entry
	{[]string{"Chromebook"}, "Хромбук"},
	{[]string{"Chrome"}, "Хром"},
	{[]string{"NixOS"}, "Никс О Эс"},
	{[]string{"openSUSE"}, "Опен Сузе"},
	{[]string{"SUSE"}, "Сузе"},
	{[]string{"Fedora"}, "Федора"},
	{[]string{"IBM"}, "Ай Би Эм"},
	{[]string{"Gmail"}, "Джимейл"},
	{[]string{"Firebase"}, "Файрбейс"},
	{[]string{"Xcode"}, "Икскод"},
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
	return newBrandReplacerWith(nil, withScriptOnly)
}

// newBrandReplacerWith merges the dictionary with per-episode entries (the
// glossary). The dictionary wins: an extra entry for a name it already has is
// ignored, so a curated spelling is never replaced by a generated one.
func newBrandReplacerWith(extra []brandEntry, withScriptOnly bool) brandReplacer {
	var r brandReplacer
	known := map[string]bool{}
	add := func(variants []string, to string) {
		for _, v := range variants {
			r.entries = append(r.entries, brandEntry{v, to})
			known[v] = true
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
	for _, e := range extra {
		if e.from == "" || known[e.from] {
			continue
		}
		known[e.from] = true
		r.entries = append(r.entries, e)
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

// acronymVersionRe is an allowlisted acronym with a version: "GPT-6",
// "GPT-5.6", "GPT 5.5". The acronym reads well in Latin, the digits do not
// (37%), and rule 2 already asks for «GPT шесть точка один». The writer copied
// "GPT-6" from the source anyway, and the fix call kept the digit in both
// rounds on the real 2026-09-29-2 article, so it went to the synthesizer.
var acronymVersionRe = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_])((?:API|VPN|SSD|USB|HTML|GPT)[- ](\d{1,2})(?:\.(\d{1,2}))?)(?:[^\p{L}\p{N}_.]|\.(?:[^\p{N}]|$)|$)`)

var (
	smallNumberWords = [20]string{"ноль", "один", "два", "три", "четыре", "пять", "шесть", "семь", "восемь", "девять",
		"десять", "одиннадцать", "двенадцать", "тринадцать", "четырнадцать", "пятнадцать", "шестнадцать",
		"семнадцать", "восемнадцать", "девятнадцать"}
	tensWords = [10]string{"", "", "двадцать", "тридцать", "сорок", "пятьдесят", "шестьдесят", "семьдесят", "восемьдесят", "девяносто"}
)

// numberWords0to99 spells n (0–99) in the nominative.
func numberWords0to99(n int) string {
	switch {
	case n < 20:
		return smallNumberWords[n]
	case n%10 == 0:
		return tensWords[n/10]
	}
	return tensWords[n/10] + " " + smallNumberWords[n%10]
}

// spellAcronymVersions turns "GPT-5.6" into «GPT пять точка шесть» and returns
// how many it changed.
func spellAcronymVersions(text string) (string, int) {
	var b strings.Builder
	n, last := 0, 0
	for _, m := range acronymVersionRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[2], m[3]
		acr := text[start : strings.IndexAny(text[start:], "- ")+start]
		major, _ := strconv.Atoi(text[m[4]:m[5]])
		words := acr + " " + numberWords0to99(major)
		if m[6] >= 0 {
			minor := text[m[6]:m[7]]
			words += " точка "
			if len(minor) == 2 && minor[0] == '0' {
				words += "ноль "
			}
			v, _ := strconv.Atoi(minor)
			words += numberWords0to99(v)
		}
		b.WriteString(text[last:start])
		b.WriteString(words)
		last = end
		n++
	}
	if n == 0 {
		return text, 0
	}
	b.WriteString(text[last:])
	return b.String(), n
}
