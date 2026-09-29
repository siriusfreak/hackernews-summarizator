package podcast

import (
	"regexp"
	"sort"
	"strings"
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
//   - hearsay («я слышал», «у нас на работе») is an invented source.
const (
	gateDigit    = "digit"
	gateLatin    = "latin"
	gateSymbol   = "symbol"
	gateAbbrev   = "abbrev"
	gateURL      = "url"
	gateTooShort = "too_short"
	gateStage    = "stage"
	gateHearsay  = "hearsay"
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

	softMarkupRe = regexp.MustCompile("[*#_`\\[\\]<>{}|~^\\\\]")
	softParenRe  = regexp.MustCompile(`[()]`)
	softDashRe   = regexp.MustCompile(`\s[—–-]\s|^[—–-]\s`)
	softNoYoRe   = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:еще|ее|нее|свое|твое|мое|плюсе)(?:[^\p{L}\p{N}_]|$)`)
	// A yes/no question needs a lexical marker: a bare «?» is heard as a
	// question 25% of the time, «, да?» 90%, «ли»/«как думаешь» 95%.
	softWhRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:что|чем|чего|как|каким|какой|какая|какое|какие|каких|почему|зачем|сколько|где|когда|кто|кого|кому|чей|чья|откуда|куда|насколько|отчего|разве|неужели|или)(?:[^\p{L}\p{N}_]|$)`)
	ynMarkRe = regexp.MustCompile(`(?i)(?:,\s*да\s*\?$|,\s*верно\s*\?$|,\s*правда\s*\?$|,\s*так\s*\?$|,\s*нет\s*\?$|(?:^|[^\p{L}\p{N}_])ли(?:[^\p{L}\p{N}_]|$)|думаешь|считаешь|или нет|правда ли|скажи|неужели|разве|согласишься)`)
)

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
// "Dots." as Dots).
func disallowedLatin(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range gateLatinRe.FindAllString(text, -1) {
		w = strings.TrimRight(w, ".-")
		if allowedLatin[w] || seen[w] {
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
	gateLatin:    "contains Latin letters (%s): write names in Cyrillic transcription; only API, VPN, SSD, USB, HTML, GPT may stay in Latin",
	gateSymbol:   "contains a symbol such as % $ € ₽ №: say it in words",
	gateAbbrev:   "contains a contraction (т. е., и т. д., млн, млрд, тыс., г.): write it out in full",
	gateTooShort: "too short for the synthesizer: make it a full sentence of at least four words with the same meaning",
	gateURL:      "contains a web address or domain: replace it with a plain description such as «в блоге компании»",
	gateHearsay:  "a host claims hearsay or personal experience («я слышал», «я читал», «если я правильно помню»): say the same thing without it, as a plain question or statement",
	gateStage:    "contains a stage direction such as (смеётся) or [пауза]: remove it and keep only the spoken words",
	gateForeign:  "contains Chinese, Japanese or Korean characters: write the whole line in Russian",
}

// gateMessage renders the fix instruction for one violation of text.
func gateMessage(code, text string) string {
	msg := gateMessages[code]
	if code == gateLatin {
		return strings.Replace(msg, "%s", strings.Join(disallowedLatin(text), ", "), 1)
	}
	return msg
}
