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
// kept, each once; the rest of the reply is ignored.
func parseGlossaryReply(raw string, items []string) (kept []brandEntry, dropped map[string]string) {
	want := map[string]string{} // lower-cased item → item as requested
	for _, it := range items {
		want[strings.ToLower(it)] = it
	}
	done := map[string]bool{}
	dropped = map[string]string{}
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
			dropped[item] = reason + ": " + spoken
			continue
		}
		kept = append(kept, brandEntry{item, spoken})
	}
	for _, it := range items {
		if !done[it] {
			dropped[it] = "not answered"
		}
	}
	return kept, dropped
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

// glossary makes the one glossary call for the article and title (already
// through the dictionary). A failed call or an unusable answer leaves the
// episode with the dictionary alone: the writer then transcribes as before,
// which is worse but not broken.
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
	kept, dropped := parseGlossaryReply(raw, items)
	st.GlossaryKept = len(kept)
	for _, it := range items {
		if reason, ok := dropped[it]; ok && !strings.HasPrefix(reason, "translated") {
			w.logger.Info("podcast: glossary entry dropped", "item", it, "reason", reason)
		}
	}
	w.logger.Info("podcast: glossary", "slug", slug, "items", len(items), "kept", len(kept),
		"entries", glossaryForLog(kept))
	return newEpisodeNames(kept)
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
