package podcast

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Deterministic cleanup after the fix pass. The writer runs without reasoning
// (reasoning_effort "none": 0 of 110 calls came back empty vs 3 of 65 with
// "low"), so it cannot self-check its tics; these rules remove the ones that
// survived the prompt in the r4 runs.

var (
	// A standalone agreement sentence opening a turn («Именно. X»): 4–13 per
	// script before the trim, which removed 2–11.
	agreeSentenceRe = regexp.MustCompile(`(?i)^(?:Да,\s*)?(?:именно так|именно|вот именно|совершенно верно|точно|верно|согласен|согласна)[.!]\s+`)
	// Presenter fillers the prompt bans and the TTS distorts («Хм», «Эм»).
	fillerStartRe = regexp.MustCompile(`(?i)^(?:Итак|Ага|Ну что ж|Что ж|Хм|Эм),\s+`)
	// A confirmation question without a lexical marker. The TTS gives «?» no
	// rising pitch: a bare yes/no question is heard as one 25% of the time,
	// with «, да?» 90%.
	confirmQuestionRe = regexp.MustCompile(`^(?:То есть|Получается|Значит|Так значит|Выходит|Так что|Иначе говоря)(?:[^\p{L}\p{N}_?][^?]*)?\?$`)
)

// minTrimmedRunes keeps a trim from leaving a turn shorter than the TTS
// handles reliably (97% correct from 12 characters up).
const minTrimmedRunes = 12

// trimOpeners drops a leading agreement sentence and a leading filler.
func trimOpeners(text string) (string, bool) {
	out := text
	if loc := agreeSentenceRe.FindStringIndex(out); loc != nil && loc[1] < len(out) {
		out = out[loc[1]:]
	}
	if loc := fillerStartRe.FindStringIndex(out); loc != nil && loc[1] < len(out) {
		out = out[loc[1]:]
	}
	if out == text || utf8.RuneCountInString(out) < minTrimmedRunes {
		return text, false
	}
	return upperFirstRune(out), true
}

// markConfirmation turns «То есть X?» into «То есть X, да?». It fires at most
// once per turn and never in a turn that already has «да?»: the tag was
// already overused (5–12 per episode) and a second one in the same breath
// sounds like a tic.
func markConfirmation(text string) (string, bool) {
	if strings.Contains(text, "да?") {
		return text, false
	}
	sents := Sentences(text)
	for i, s := range sents {
		if confirmQuestionRe.MatchString(s) && !ynMarkRe.MatchString(s) {
			sents[i] = strings.TrimRight(strings.TrimSuffix(s, "?"), " ,") + ", да?"
			return strings.Join(sents, " "), true
		}
	}
	return text, false
}

// stripHostLabel removes a leading "Имя:" when the name is one of the hosts or
// A/B — labels are read aloud (5 of 6 clips). Other "Word:" openings are
// content («Возражение: запрещать нужно…») and stay.
func stripHostLabel(text string, names [2]string) string {
	for i := 0; i < 3; i++ {
		t := strings.TrimSpace(text)
		colon := strings.IndexAny(t, ":：")
		if colon <= 0 || colon > 64 {
			return t
		}
		if _, ok := speakerOf(t[:colon], names); !ok {
			return t
		}
		_, size := utf8.DecodeRuneInString(t[colon:])
		text = t[colon+size:]
	}
	return strings.TrimSpace(text)
}

// normQuote is the r4 quote normalization: lowercase, ё→е, collapsed spaces,
// edge punctuation trimmed.
func normQuote(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "ё", "е")
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, " .,!?…«»\"'")
}

var quoteWordRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// quoteInText is the judge's structural check: the flagged quote must be in
// the line (after normalization), or at least 60% of its words longer than
// two letters must be. Judges quote loosely; a flag whose quote is nowhere in
// the line points at nothing a rewrite could fix. A quote with no word longer
// than two letters («с», «и») is no quote at all: as a substring it would
// match — and the sentence-drop fallback would delete — almost any sentence.
func quoteInText(quote, text string) bool {
	q, t := normQuote(quote), normQuote(text)
	var qw []string
	for _, w := range quoteWordRe.FindAllString(q, -1) {
		if utf8.RuneCountInString(w) > 2 {
			qw = append(qw, w)
		}
	}
	if len(qw) == 0 {
		return false
	}
	if strings.Contains(t, q) {
		return true
	}
	tw := map[string]bool{}
	for _, w := range quoteWordRe.FindAllString(t, -1) {
		tw[w] = true
	}
	hit := 0
	for _, w := range qw {
		if tw[w] {
			hit++
		}
	}
	return float64(hit)/float64(len(qw)) >= 0.6
}

// dropSentenceWith removes the sentence(s) carrying quote. ok is false when no
// sentence matches. empty reports that nothing would be left — the whole turn
// is the unsupported claim.
func dropSentenceWith(text, quote string) (out string, ok, empty bool) {
	sents := Sentences(text)
	q := normQuote(quote)
	if r := []rune(q); len(r) > 40 {
		q = string(r[:40])
	}
	if q == "" || !quoteInText(quote, text) {
		return text, false, false
	}
	var keep []string
	for _, s := range sents {
		if !strings.Contains(strings.ReplaceAll(strings.ToLower(s), "ё", "е"), q) {
			keep = append(keep, s)
		}
	}
	if len(keep) == len(sents) {
		// The judge quoted loosely: fall back to the same fuzzy match the
		// structural filter accepted the flag with.
		keep = keep[:0]
		for _, s := range sents {
			if !quoteInText(quote, s) {
				keep = append(keep, s)
			}
		}
	}
	switch {
	case len(keep) == len(sents):
		return text, false, false
	case len(keep) == 0:
		return "", true, true
	}
	return strings.Join(keep, " "), true, false
}
