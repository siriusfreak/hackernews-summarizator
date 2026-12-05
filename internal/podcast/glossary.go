package podcast

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The per-episode glossary: ONE spoken form for every Latin-script name of the
// article, decided once, before any segment is written.
//
// Why: brandDictionary covers the names the writer meets most often, and the
// real 2026-09-29-2 digest had 62 other Latin names. The writer copied them in
// Latin, 23 of 66 turns failed the Latin gate, and each per-segment fix call
// transcribed its own way: Muse became «Муза» in the opening and «Мьюз» later,
// ChromeOS «Хром ОС» in one segment and «Хромбук Ос» (a product that does not
// exist) in another; the earlier run of the same digest had «Муз» and «Мьюз»
// in one episode. Applied to the article, the glossary shows the writer, the
// judge and the fixer one spelling; applied to the script, it catches Latin
// that slipped through without a fix call.

// glossaryCandidateRe finds a Latin name: a word with a capital letter
// (openSUSE, iOS, GPT-6), with the capitalised words that follow it (Golden
// Gate, Business Premium). A lowercase-only word is an English common noun
// the writer translates.
var glossaryCandidateRe = regexp.MustCompile(`[a-z]*[A-Z][A-Za-z0-9+#&'.\-]*(?: [A-Z][A-Za-z0-9+#&'.\-]*)*`)

// maxGlossaryItems bounds the call: the real digest had 62 names after the
// dictionary, and a list much longer than that is a sign of text that is not
// a review (code, a log) rather than of more names.
const maxGlossaryItems = 80

// glossaryCandidates lists the Latin names of the texts in order of first
// appearance. An allowlisted acronym or a bare version splits a name and is
// left out («Decisions API» is Decisions, «GPT-6 Sol» is Sol): asked for
// «Decisions API», the model answered «Десижнс Ай Пи Ай» although the
// prompt says API stays Latin.
func glossaryCandidates(texts ...string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(words []string) bool {
		item := strings.TrimRight(strings.Join(words, " "), ".-")
		if item == "" || seen[item] {
			return false
		}
		seen[item] = true
		out = append(out, item)
		return len(out) == maxGlossaryItems
	}
	for _, text := range texts {
		for _, m := range glossaryCandidateRe.FindAllString(text, -1) {
			for _, phrase := range strings.Split(m, ". ") {
				var run []string
				for _, w := range strings.Fields(phrase) {
					if len(latinNameWords(w)) > 0 {
						run = append(run, w)
						continue
					}
					if len(run) > 0 && add(run) {
						return out
					}
					run = nil
				}
				if len(run) > 0 && add(run) {
					return out
				}
			}
		}
	}
	return out
}

// latinNameWords are the Latin words of s outside the allowlist once digits
// are set aside: "GPT-6 Sol" is only Sol.
func latinNameWords(s string) []string {
	return disallowedLatin(gateDigitRe.ReplaceAllString(s, " "))
}

var (
	glossaryLineRe = regexp.MustCompile(`^\s*(?:[-*•]\s+|\d{1,3}[.)]\s+)?(.+?)\s*\|\s*(.+?)\s*$`)
	// Two or more single-letter tokens in a row («О С», «С У З Е», «Да В О»),
	// even И and Ю: a name has a spoken form without them.
	glossaryLetterRunRe = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])\p{Cyrillic}\s+\p{Cyrillic}(?:[^\p{L}\p{N}]|$)`)
	glossaryDigitsRe    = regexp.MustCompile(`\p{Nd}+`)
	// A hyphen between letter names («Ай-Би-Эм»): hyphenated letter spellings
	// scored 0.49, worse than leaving the Latin (0.68).
	glossaryHyphenLettersRe = regexp.MustCompile(`(?:^|[^\p{L}])\p{L}{1,2}-\p{L}{1,3}(?:[^\p{L}]|$)`)
)

// glossaryReject says why a spoken form cannot be used for item, or "" to
// keep it. The fix call's rewrites that shipped as letter garbage («Опен С У З
// Е», «Никс О С», «Да ВО») are what this refuses; a refused item stays Latin in
// the article, and the writer transcribes it as it did before the glossary.
func glossaryReject(item, spoken string) string {
	switch {
	case spoken == "-" || spoken == "—" || spoken == "–":
		return "translated"
	case !strings.ContainsFunc(spoken, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }):
		return "no Cyrillic"
	case strings.ContainsFunc(spoken, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) && !isRussianLetter(r) }):
		return "non-Russian letters" // «Ситізенс Банк» with a Ukrainian і, in a live run
	case utf8.RuneCountInString(spoken) > 3*utf8.RuneCountInString(item)+20:
		return "too long"
	case strings.ContainsFunc(spoken, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" -.+#&'", r)
	}):
		return "punctuation" // a comment in brackets, a list, a quote
	case len(latinNameWords(spoken)) > 0:
		return "Latin left: " + strings.Join(latinNameWords(spoken), ",")
	case glossaryLetterRunRe.MatchString(spoken):
		return "single letters"
	case glossaryHyphenLettersRe.MatchString(spoken):
		return "hyphenated letters"
	}
	// Digits stay digits, both ways: «Нео Фейс Эм Форти» for NeoFace M40
	// turned a number into an English word in a live run.
	for _, d := range glossaryDigitsRe.FindAllString(spoken, -1) {
		if !strings.Contains(item, d) {
			return "new digits " + d
		}
	}
	for _, d := range glossaryDigitsRe.FindAllString(item, -1) {
		if !strings.Contains(spoken, d) {
			return "digits lost " + d
		}
	}
	for _, code := range hardViolations(spoken) {
		switch code {
		case gateTooShort, gateDigit, gateLatin: // a bare name is short; digits and Latin are checked above
		default:
			return "fails " + code
		}
	}
	// An all-caps token of two or three letters is read as a syllable or as
	// letters at random («Да ВО» for DAWO), unless the whole item is an
	// acronym said as that one word.
	tokens := strings.Fields(spoken)
	for _, tok := range tokens {
		tok = strings.TrimFunc(tok, func(r rune) bool { return !unicode.IsLetter(r) })
		n := utf8.RuneCountInString(tok)
		if n < 2 || n > 3 || strings.ToUpper(tok) != tok ||
			strings.ContainsFunc(tok, func(r rune) bool { return !unicode.Is(unicode.Cyrillic, r) }) {
			continue // GPT in «GPT-6 Сол» is allowlisted Latin, not a syllable
		}
		if len(tokens) == 1 && strings.ToUpper(item) == item {
			continue
		}
		return "capital syllable " + tok
	}
	return ""
}

func isRussianLetter(r rune) bool {
	return (r >= 'а' && r <= 'я') || (r >= 'А' && r <= 'Я') || r == 'ё' || r == 'Ё'
}

// parseGlossaryReply reads "<item>|<spoken>" lines. Only requested items are
// kept, each once; the rest of the reply is ignored. dropped says why an item
// was not kept: "<reason>: <spoken>", or "not answered".
func parseGlossaryReply(raw string, items []string) (kept []brandEntry, dropped map[string]string) {
	kept, refused := parseGlossaryAnswers(raw, items)
	dropped = map[string]string{}
	for _, it := range items {
		if r, ok := refused[it]; ok {
			dropped[it] = r.String()
		}
	}
	return kept, dropped
}

// glossaryRefusal is an item the glossary could not keep: the reason and
// the refused spoken form ("" when the item was not answered).
type glossaryRefusal struct {
	reason, spoken string
}

func (r glossaryRefusal) String() string {
	if r.spoken == "" && r.reason == glossaryNotAnswered {
		return r.reason
	}
	return r.reason + ": " + r.spoken
}

const glossaryNotAnswered = "not answered"

// parseGlossaryAnswers is parseGlossaryReply with every requested item that
// was not kept in refused.
func parseGlossaryAnswers(raw string, items []string) (kept []brandEntry, refused map[string]glossaryRefusal) {
	want := map[string]string{} // lower-cased item → item as requested
	for _, it := range items {
		want[strings.ToLower(it)] = it
	}
	done := map[string]bool{}
	refused = map[string]glossaryRefusal{}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r", ""), "\n") {
		m := glossaryLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		item, ok := want[strings.ToLower(strings.Trim(m[1], " «»\"'`"))]
		if !ok || done[item] {
			continue
		}
		done[item] = true
		spoken := strings.Join(strings.Fields(strings.Trim(m[2], " «»\"'`")), " ")
		if reason := glossaryReject(item, spoken); reason != "" {
			refused[item] = glossaryRefusal{reason, spoken}
			continue
		}
		kept = append(kept, brandEntry{item, spoken})
	}
	for _, it := range items {
		if !done[it] {
			refused[it] = glossaryRefusal{reason: glossaryNotAnswered}
		}
	}
	return kept, refused
}

// glossaryRetryItems are the refused items worth asking about once more:
// not the ones answered "-" (translated, on purpose), and not a case variant
// of a kept or already listed item. "Flock Safety" and "FLOCK SAFETY" are one
// key of the reply's lookup, so one of them always comes back "not
// answered", and asking again would only collide again.
func glossaryRetryItems(items []string, kept []brandEntry, refused map[string]glossaryRefusal) []string {
	seen := map[string]bool{}
	for _, e := range kept {
		seen[strings.ToLower(e.from)] = true
	}
	var out []string
	for _, it := range items {
		r, ok := refused[it]
		if !ok || r.reason == "translated" || seen[strings.ToLower(it)] {
			continue
		}
		seen[strings.ToLower(it)] = true
		out = append(out, it)
	}
	return out
}

// glossaryRefusalHint is the retry prompt's line for one refused item: what
// was refused and what to write instead.
func glossaryRefusalHint(item string, r glossaryRefusal) string {
	if r.reason == glossaryNotAnswered {
		return fmt.Sprintf("- %s: you gave no answer for it.", item)
	}
	var advice string
	switch {
	case strings.HasPrefix(r.reason, "capital syllable"):
		advice = "an acronym said as a word is written as a word with one capital (DAWO → Даво, GIS → Гис); " +
			"spelled out, it uses the English letter names as separate words (GIS → Джи Ай Эс)"
	case r.reason == "single letters":
		advice = "never bare Cyrillic letters: spell the letters with the English letter names (IBM → Ай Би Эм), or say the name as a word"
	case r.reason == "hyphenated letters":
		advice = "letter names are separate capitalised words, without hyphens (Ай Би Эм)"
	case strings.HasPrefix(r.reason, "Latin left"), r.reason == "no Cyrillic":
		advice = "write the whole name in Cyrillic"
	case r.reason == "non-Russian letters":
		advice = "use Russian letters only"
	case strings.HasPrefix(r.reason, "new digits"), strings.HasPrefix(r.reason, "digits lost"):
		advice = "keep every digit exactly as it is, as digits"
	default:
		advice = "give only the spoken name, with no comment or punctuation"
	}
	return fmt.Sprintf("- %s: your answer «%s» was refused (%s): %s.", item, r.spoken, r.reason, advice)
}

// englishLetterNames are the letter names Russian engineers spell an acronym
// with (glossary.txt: IBM → Ай Би Эм).
var englishLetterNames = map[rune]string{
	'A': "Эй", 'B': "Би", 'C': "Си", 'D': "Ди", 'E': "И", 'F': "Эф", 'G': "Джи", 'H': "Эйч", 'I': "Ай",
	'J': "Джей", 'K': "Кей", 'L': "Эл", 'M': "Эм", 'N': "Эн", 'O': "О", 'P': "Пи", 'Q': "Кью", 'R': "Ар",
	'S': "Эс", 'T': "Ти", 'U': "Ю", 'V': "Ви", 'W': "Дабл Ю", 'X': "Икс", 'Y': "Уай", 'Z': "Зед",
}

var latinCapsRunRe = regexp.MustCompile(`[A-Z]{2,}`)

// spellCapitalSyllable repairs a spoken form refused as a "capital syllable"
// without the model: the all-caps Cyrillic token becomes the English letter
// names of the item's one Latin capital run of the same length (ArcGIS,
// «Арк ГИС» → «Арк Джи Ай Эс»). ok is false when there is no such single run
// or the result is refused too.
func spellCapitalSyllable(item string, r glossaryRefusal) (string, bool) {
	tok, ok := strings.CutPrefix(r.reason, "capital syllable ")
	if !ok || tok == "" {
		return "", false
	}
	var runs []string
	for _, run := range latinCapsRunRe.FindAllString(item, -1) {
		if utf8.RuneCountInString(run) == utf8.RuneCountInString(tok) {
			runs = append(runs, run)
		}
	}
	if len(runs) != 1 {
		return "", false
	}
	names := make([]string, 0, len(runs[0]))
	for _, c := range runs[0] {
		names = append(names, englishLetterNames[c])
	}
	words := strings.Fields(r.spoken)
	replaced := false
	for i, w := range words {
		if strings.TrimFunc(w, func(c rune) bool { return !unicode.IsLetter(c) }) == tok {
			words[i] = strings.Replace(w, tok, strings.Join(names, " "), 1)
			replaced = true
			break
		}
	}
	if !replaced {
		return "", false
	}
	spoken := strings.Join(words, " ")
	if glossaryReject(item, spoken) != "" {
		return "", false
	}
	return spoken, true
}

// episodeNames is how names are spelled in one episode: the dictionary plus
// the glossary.
type episodeNames struct {
	article brandReplacer // over the article and the title
	script  brandReplacer // over the turns: also fixes Cyrillic «ГПТ», «АПИ»
	spoken  []string      // every spoken form, for the NAMES note
}

// forArticle transcribes the names of an article (or title) text.
func (ep episodeNames) forArticle(text string) (string, int) {
	out, n := ep.article.Replace(text)
	out, k := spellAcronymVersions(out)
	return out, n + k
}

// forScript transcribes the names left in a turn.
func (ep episodeNames) forScript(text string) (string, int) {
	out, n := ep.script.Replace(text)
	out, k := spellAcronymVersions(out)
	return out, n + k
}

func newEpisodeNames(glossary []brandEntry) episodeNames {
	ep := episodeNames{
		article: newBrandReplacerWith(glossary, false),
		script:  newBrandReplacerWith(glossary, true),
	}
	seen := map[string]bool{}
	for _, e := range ep.article.entries {
		if !seen[e.to] {
			seen[e.to] = true
			ep.spoken = append(ep.spoken, e.to)
		}
	}
	return ep
}

// glossary makes the glossary call for the article and title (already
// through the dictionary). A failed call or an unusable answer leaves the
// episode with the dictionary alone: the writer then transcribes as before,
// which is worse but not broken.
//
// Refused items get one more call, told why (glossaryRefusalHint), and an
// item still refused as a "capital syllable" is spelled out without the
// model (spellCapitalSyllable). A refused item stays Latin, and then every
// segment and every fix call transcribes it on its own: in the 49884363 E2E,
// ArcGIS («Арк ГИС», refused) was spoken four ways in one episode — «Арк Джи
// Ай Эс», «Арч Джи Ай Эс», «Арк Джи Ай Ай Эс», and twice «Эсри Ар Си Джи Ай
// Эс» with the vendor merged in — although it was the name the article used
// most after Flock.
func (w *Writer) glossary(ctx context.Context, slug, title, article string, st *WriteStats) episodeNames {
	items := glossaryCandidates(title, article)
	st.GlossaryItems = len(items)
	if len(items) == 0 {
		return newEpisodeNames(nil)
	}
	prompt, err := fillPrompt(scriptPrompts.glossary, map[string]string{"ITEMS": strings.Join(items, "\n")})
	if err != nil {
		w.logger.Error("podcast: glossary prompt", "err", err)
		return newEpisodeNames(nil)
	}
	st.WriterCalls++
	raw, _, err := completeText(ctx, w.llm, prompt)
	if err != nil {
		w.logger.Warn("podcast: glossary call failed, names are left to the writer", "slug", slug, "items", len(items), "err", err)
		return newEpisodeNames(nil)
	}
	kept, refused := parseGlossaryAnswers(raw, items)
	for _, it := range items {
		if r, ok := refused[it]; ok && r.reason != "translated" {
			w.logger.Info("podcast: glossary entry dropped", "item", it, "reason", r.String())
		}
	}
	if retry := glossaryRetryItems(items, kept, refused); len(retry) > 0 {
		kept = append(kept, w.glossaryRetry(ctx, slug, retry, refused, st)...)
	}
	st.GlossaryKept = len(kept)
	w.logger.Info("podcast: glossary", "slug", slug, "items", len(items), "kept", len(kept),
		"entries", glossaryForLog(kept))
	return newEpisodeNames(kept)
}

// glossaryRetry asks once more for the refused items, saying why each was
// refused, and spells out what is still a capital syllable. refused is
// updated with the retry's refusals.
func (w *Writer) glossaryRetry(ctx context.Context, slug string, retry []string, refused map[string]glossaryRefusal, st *WriteStats) []brandEntry {
	prompt, err := fillPrompt(scriptPrompts.glossary, map[string]string{"ITEMS": strings.Join(retry, "\n")})
	if err != nil {
		w.logger.Error("podcast: glossary prompt", "err", err)
		return nil
	}
	hints := make([]string, len(retry))
	for i, it := range retry {
		hints[i] = glossaryRefusalHint(it, refused[it])
	}
	prompt = strings.TrimRight(prompt, "\n") + "\n\nYour previous answers for these items were refused:\n" +
		strings.Join(hints, "\n") + "\nAnswer again for these items only, in the same format."
	st.WriterCalls++
	var kept []brandEntry
	raw, _, err := completeText(ctx, w.llm, prompt)
	if err != nil {
		w.logger.Warn("podcast: glossary retry failed", "slug", slug, "items", len(retry), "err", err)
	} else {
		var again map[string]glossaryRefusal
		kept, again = parseGlossaryAnswers(raw, retry)
		for _, e := range kept {
			w.logger.Info("podcast: glossary entry kept on retry", "item", e.from, "spoken", e.to)
		}
		for it, r := range again {
			if r.reason != glossaryNotAnswered {
				refused[it] = r // the newer refusal is the one to repair
			}
		}
	}
	got := map[string]bool{}
	for _, e := range kept {
		got[e.from] = true
	}
	for _, it := range retry {
		if got[it] {
			continue
		}
		if spoken, ok := spellCapitalSyllable(it, refused[it]); ok {
			w.logger.Info("podcast: glossary entry spelled out", "item", it, "refused", refused[it].spoken, "spoken", spoken)
			kept = append(kept, brandEntry{it, spoken})
			continue
		}
		w.logger.Info("podcast: glossary entry still dropped", "item", it, "reason", refused[it].String())
	}
	return kept
}

func glossaryForLog(es []brandEntry) string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.from + "=" + e.to
	}
	return strings.Join(parts, "; ")
}

// note is the NAMES line of a prompt: the spoken forms that occur in text, in
// order of appearance, or "" when there are none. Only the names of the part
// being written are listed, so a name from another topic is not an
// invitation to bring that topic in.
func (ep episodeNames) note(text string) string {
	type hit struct {
		at     int
		spoken string
	}
	// Longest first, and each occurrence claimed once: «Хром» inside «Хром
	// О Эс» is not a second name.
	spoken := slices.Clone(ep.spoken)
	slices.SortStableFunc(spoken, func(a, b string) int { return len(b) - len(a) })
	var hits []hit
	for _, s := range spoken {
		first := -1
		for {
			at := wholeWordIndex(text, s)
			if at < 0 {
				break
			}
			if first < 0 {
				first = at
			}
			text = text[:at] + strings.Repeat(" ", len(s)) + text[at+len(s):]
		}
		if first >= 0 {
			hits = append(hits, hit{first, s})
		}
	}
	if len(hits) == 0 {
		return ""
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return a.at - b.at })
	list := make([]string, len(hits))
	for i, h := range hits {
		list[i] = h.spoken
	}
	return fmt.Sprintf("NAMES: the SOURCE spells these names the way the listener must hear them; write them exactly so, declined as usual: %s.", strings.Join(list, ", "))
}

// wholeWordIndex is the first index of word in text that is not part of a
// longer word, or -1.
func wholeWordIndex(text, word string) int {
	for from := 0; from < len(text); {
		i := strings.Index(text[from:], word)
		if i < 0 {
			return -1
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[i+len(word):])
		if (i == 0 || !isBrandWordRune(before)) && (i+len(word) == len(text) || !isBrandWordRune(after)) {
			return i
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		from = i + size
	}
	return -1
}
