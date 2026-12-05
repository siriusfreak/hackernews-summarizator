package podcast

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"hackernews-summarizator/internal/textguard"
)

// Hard gates: a turn that trips one goes back to the writer (fix call), and a
// rewrite that trips one is rejected. Each is a measured TTS defect:
//   - digits are read right 37% of the time, number words 100%;
//   - Latin names are heard 64% of the time vs 93% in Cyrillic transcription,
//     and they damage the words around them (Rust → «рост»); only the six
//     acronyms below read well as written;
//   - % $ € £ ₽ № and the contractions млрд/млн/тыс./г./т. е. are misread or
//     spelled letter by letter (0 of 18);
//   - URLs and bare domains become letter garbage (6 of 6, +8 s);
//   - turns under 12 characters synthesize correctly 38–93% of the time vs 97%;
//   - stage directions are read aloud (17 of 18);
//   - hearsay («я слышал», «у нас на работе») is an invented source;
//   - an acronym as bare Cyrillic letters («Опен С У З Е», «Никс О С») is read
//     as prepositions and sounds: whisper heard «А пенсия СУЕ» on the real
//     2026-09-29-2 episode, where 7 such rewrites passed every other gate;
//   - two numbers joined by «и» before one unit are one garbled figure: the
//     source's «$2/$10» became «два и десять долларов», heard as 2,10.
const (
	gateDigit    = "digit"
	gateLatin    = "latin"
	gateSymbol   = "symbol"
	gateAbbrev   = "abbrev"
	gateURL      = "url"
	gateTooShort = "too_short"
	gateStage    = "stage"
	gateHearsay  = "hearsay"
	gateLetters  = "spelled_letters"
	gateNumPair  = "garbled_number"
	// gateForeign: Chinese-trained models occasionally splice a CJK morpheme
	// into a Russian word (the digest guards against it too); the TTS would
	// read it as noise.
	gateForeign = "foreign_script"
)

// Soft checks are tracked for the log only: the normalizer handles dashes,
// brackets and markup, Chunks splits long turns, and the rest are style.
const (
	softTooLong      = "too_long"
	softLongSentence = "long_sentence"
	softDash         = "dash"
	softParen        = "paren"
	softMarkup       = "markup"
	softNoYo         = "no_yo"
	softBareYN       = "bare_yn_question"
)

// allowedLatin read well as written (5–6 of 6), and the prompt tells the writer
// to keep exactly these in Latin.
var allowedLatin = map[string]bool{"API": true, "VPN": true, "SSD": true, "USB": true, "HTML": true, "GPT": true}

// Go's RE2 has an ASCII-only \b, so word boundaries are spelled out with
// (?:^|[^\p{L}\p{N}_]) … (?:[^\p{L}\p{N}_]|$).
var (
	gateDigitRe  = regexp.MustCompile(`\p{Nd}`)
	gateLatinRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+#.\-]*`)
	gateSymbolRe = regexp.MustCompile(`[%$€£₽№]`)
	gateAbbrevRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:млрд|млн|тыс\.|т\.\s?е\.|т\.\s?д\.|т\.\s?п\.|т\.\s?к\.|т\.\s?ч\.|и др\.|т\.\s?н\.)|\sг\.(?:\s|$)`)
	gateURLRe    = regexp.MustCompile(`(?i)https?://|www\.|(?:^|[^\p{L}\p{N}_-])[\p{L}\p{N}_-]+\.(?:com|org|net|io|ai|dev|ru|me|app|co|so|sh)(?:[^\p{L}\p{N}_]|$)`)
	// A stage direction is the lexicon inside brackets or asterisks: the
	// bare word («музыка») is ordinary speech.
	gateStageRe   = regexp.MustCompile(`(?i)[(\[*][^()\[\]*]{0,60}(?:сме[её]тся|смеются|смех|хохоч|пауза|вздыха|усмеха|улыба|хихика|кашля|музыка|аплодисмент|ш[её]пот|шепчет|вздох)[^()\[\]*]{0,60}[)\]*]`)
	gateHearsayRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:я слышал\p{L}*|я читал\p{L}*|если я правильно помню|насколько я помню|я вчера|у нас на работе)(?:[^\p{L}\p{N}_]|$)`)
	// A run of single capital Cyrillic letters («С У З Е», «О С»), and a lone
	// capital consonant after a lowercase word («к С»). Over the 5,216 turns
	// of the e2e script, the implementation run and all 58 r4 scripts, it
	// flags the three e2e turns above and «И П А» (IPA) twice; the only
	// harmless hit is «буквы Р».
	gateLetterRunRe = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])([А-ЯЁ](?:\s+[А-ЯЁ])+)(?:[^\p{L}\p{N}]|$)`)
	gateLoneConsRe  = regexp.MustCompile(`\p{L}*[\p{Ll},]\s+[БВГДЖЗЙКЛМНПРСТФХЦЧШЩ](?:[^\p{L}\p{N}]|$)`)
	// Cardinal «N и M <unit>»: ordinals and years («в двадцать пятом и
	// двадцать шестом годах») do not match the nominative number words. Over
	// the same 5,216 turns it flags exactly the two e2e defects.
	gateNumPairRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])` + numWordRe + `\s+и\s+` + numWordRe +
		`\s+(?:миллиард|миллион|тысяч|доллар|евро|цент|процент|фунт|рубл)\p{L}*`)

	softMarkupRe = regexp.MustCompile("[*#_`\\[\\]<>{}|~^\\\\]")
	softParenRe  = regexp.MustCompile(`[()]`)
	softDashRe   = regexp.MustCompile(`\s[—–-]\s|^[—–-]\s`)
	softNoYoRe   = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:еще|ее|нее|свое|твое|мое|плюсе)(?:[^\p{L}\p{N}_]|$)`)
	// A yes/no question needs a lexical marker: a bare «?» is heard as a
	// question 25% of the time, «, да?» 90%, «ли»/«как думаешь» 95%.
	softWhRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:что|чем|чего|как|каким|какой|какая|какое|какие|каких|почему|зачем|сколько|где|когда|кто|кого|кому|чей|чья|откуда|куда|насколько|отчего|разве|неужели|или)(?:[^\p{L}\p{N}_]|$)`)
	ynMarkRe = regexp.MustCompile(`(?i)(?:,\s*да\s*\?$|,\s*верно\s*\?$|,\s*правда\s*\?$|,\s*так\s*\?$|,\s*нет\s*\?$|(?:^|[^\p{L}\p{N}_])ли(?:[^\p{L}\p{N}_]|$)|думаешь|считаешь|или нет|правда ли|скажи|неужели|разве|согласишься)`)
)

// numWordRe is a cardinal number word in the nominative, as a regexp group.
const numWordRe = `(?:ноль|один|одна|два|две|три|четыре|пять|шесть|семь|восемь|девять|десять|одиннадцать|` +
	`двенадцать|тринадцать|четырнадцать|пятнадцать|шестнадцать|семнадцать|восемнадцать|девятнадцать|` +
	`двадцать|тридцать|сорок|пятьдесят|шестьдесят|семьдесят|восемьдесят|девяносто|сто)`

// spelledLetters reports an acronym written as single Cyrillic letters.
func spelledLetters(t string) bool { return len(spelledLetterFragments(t)) > 0 }

// spelledLetterFragments are the single-letter spellings in t, for the fix
// call: told only «written as single letters», the fixer kept «Нео Фейс М
// сорок» twice in a live run. A run needs two letters other than И and Ю:
// those two are rule 2's own letter names for E and U («И Ю Ви» for EUV, «Ю И
// Эф Ай» for UEFI), and a capital preposition may start a sentence before one
// («В И Эф Эф считают…»).
func spelledLetterFragments(t string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	var runs [][2]int
	for _, m := range gateLetterRunRe.FindAllStringSubmatchIndex(t, -1) {
		n := 0
		for _, r := range t[m[2]:m[3]] {
			if unicode.IsUpper(r) && r != 'И' && r != 'Ю' {
				n++
			}
		}
		if n >= 2 {
			runs = append(runs, [2]int{m[2], m[3]})
			add(t[m[2]:m[3]])
		}
	}
	for _, m := range gateLoneConsRe.FindAllStringIndex(t, -1) {
		f := strings.TrimRightFunc(t[m[0]:m[1]], func(r rune) bool { return !unicode.IsLetter(r) })
		letter := m[0] + len(f) - 2 // the capital consonant: two bytes in UTF-8
		inRun := false
		for _, r := range runs {
			inRun = inRun || letter >= r[0] && letter < r[1]
		}
		if !inRun {
			add(f)
		}
	}
	return out
}

// isEmojiOrArrow covers emoji, pictographs, dingbats and arrows: an emoji
// mid-sentence adds a 1.4 s gap, and «🚀» once turned a label into «Ви».
func isEmojiOrArrow(r rune) bool {
	return (r >= 0x1F000 && r <= 0x1FAFF) || (r >= 0x2600 && r <= 0x27BF) ||
		(r >= 0x2B00 && r <= 0x2BFF) || r == 0xFE0F || r == 0x20E3 || (r >= 0x2190 && r <= 0x21FF)
}

// hardViolations lists the hard gates a turn fails, sorted.
func hardViolations(text string) []string {
	var v []string
	if gateDigitRe.MatchString(text) {
		v = append(v, gateDigit)
	}
	if len(disallowedLatin(text)) > 0 {
		v = append(v, gateLatin)
	}
	if gateSymbolRe.MatchString(text) {
		v = append(v, gateSymbol)
	}
	if gateAbbrevRe.MatchString(text) {
		v = append(v, gateAbbrev)
	}
	if gateURLRe.MatchString(text) {
		v = append(v, gateURL)
	}
	if utf8.RuneCountInString(text) < 12 || len(strings.Fields(text)) < 3 {
		v = append(v, gateTooShort)
	}
	if gateStageRe.MatchString(text) {
		v = append(v, gateStage)
	}
	if gateHearsayRe.MatchString(text) {
		v = append(v, gateHearsay)
	}
	if spelledLetters(text) {
		v = append(v, gateLetters)
	}
	if gateNumPairRe.MatchString(text) {
		v = append(v, gateNumPair)
	}
	if textguard.HasForeignScript(text) {
		v = append(v, gateForeign)
	}
	sort.Strings(v)
	return v
}

// softViolations lists the tracked-only checks a turn fails, sorted.
func softViolations(text string) []string {
	var v []string
	if utf8.RuneCountInString(text) > 600 {
		v = append(v, softTooLong)
	}
	sents := Sentences(text)
	for _, s := range sents {
		if utf8.RuneCountInString(s) > 200 {
			v = append(v, softLongSentence)
			break
		}
	}
	if softDashRe.MatchString(text) {
		v = append(v, softDash)
	}
	if softParenRe.MatchString(text) {
		v = append(v, softParen)
	}
	if softMarkupRe.MatchString(text) || strings.IndexFunc(text, isEmojiOrArrow) >= 0 {
		v = append(v, softMarkup)
	}
	if softNoYoRe.MatchString(text) {
		v = append(v, softNoYo)
	}
	for _, s := range sents {
		if strings.HasSuffix(s, "?") && !softWhRe.MatchString(s) && !ynMarkRe.MatchString(s) {
			v = append(v, softBareYN)
			break
		}
	}
	sort.Strings(v)
	return v
}

// disallowedLatin returns the Latin words of text outside the allowlist,
// sorted and unique, without trailing dots or hyphens ("GPT-" counts as GPT,
// "Dots." as Dots). A version glued to an allowlisted acronym is the digit
// gate's business: "GPT-6" counts as GPT, not as a name to transcribe (the fix
// call was told «contains Latin letters (GPT-6)» on the real 2026-09-29-2
// article).
func disallowedLatin(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range gateLatinRe.FindAllString(text, -1) {
		w = strings.TrimRight(w, ".-")
		if allowedLatin[w] || allowedLatin[strings.TrimRight(w, "0123456789.-")] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// gateMessages are what the fix call is told, verbatim from the r4 fix pass.
var gateMessages = map[string]string{
	gateDigit:    "contains digits: write every number in words, in the right grammatical case",
	gateLatin:    "contains Latin letters (%s): if the SOURCE writes this name in Cyrillic, use exactly that spelling; otherwise write a Cyrillic transcription; only API, VPN, SSD, USB, HTML, GPT may stay in Latin",
	gateSymbol:   "contains a symbol such as % $ € ₽ №: say it in words",
	gateAbbrev:   "contains a contraction (т. е., и т. д., млн, млрд, тыс., г.): write it out in full",
	gateTooShort: "too short for the synthesizer: make it a full sentence of at least four words with the same meaning; add no new fact, date, plan or schedule and do not copy words from the neighbouring lines",
	gateURL:      "contains a web address or domain: replace it with a plain description such as «в блоге компании»",
	gateHearsay:  "a host claims hearsay or personal experience («я слышал», «я читал», «если я правильно помню»): say the same thing without it, as a plain question or statement",
	gateStage:    "contains a stage direction such as (смеётся) or [пауза]: remove it and keep only the spoken words",
	gateForeign:  "contains Chinese, Japanese or Korean characters: write the whole line in Russian",
	gateLetters:  "an acronym or name written with single Cyrillic letters (%s) is read as prepositions and sounds: write it as the word engineers say («Сузе», «НАСА») or with the letter names from rule 2 («Ай Би Эм», «Ай О Эс», «Эм сорок»)",
	gateNumPair:  "two numbers joined by «и» before one unit are heard as one garbled figure: say a decimal as «восемь и семь десятых миллиарда» or round it; give each number of a pair its own unit, and say what each one is for only if the SOURCE says so",
}

// gateMessage renders the fix instruction for one violation of text.
func gateMessage(code, text string) string {
	msg := gateMessages[code]
	switch code {
	case gateLatin:
		return strings.Replace(msg, "%s", strings.Join(disallowedLatin(text), ", "), 1)
	case gateLetters:
		return strings.Replace(msg, "%s", "«"+strings.Join(spelledLetterFragments(text), "», «")+"»", 1)
	}
	return msg
}
