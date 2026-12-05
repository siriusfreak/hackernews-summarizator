package digest

// Locating a checker's flag in the text and cutting out the sentence that
// carries it. The grounding checks quote the fragments they could not
// support; a rewrite is the preferred way to remove them, but a rewrite can
// fail or come back short, and then the flagged claim must still go: in the
// 49884363 E2E the one fabrication the checker caught («летом 2025 заявляла
// „более 120 тысяч камер"», a relative date turned into the wrong year)
// reached both the article and the podcast because a short rewrite was
// answered by keeping the original.

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// normRune folds what a checker's quote and the text may spell differently:
// the kind of quotation mark and dash, ё, and case. Whitespace is handled by
// the caller (runs collapse to one space).
func normRune(r rune) rune {
	switch r {
	case '«', '»', '„', '“', '”', '‟', '"', '\'', '‘', '’', '‚':
		return '"'
	case '—', '–', '‒', '―', '‑', '−':
		return '-'
	case 'ё':
		return 'е'
	case 'Ё':
		return 'е'
	}
	return unicode.ToLower(r)
}

// normalized is text folded by normRune with whitespace runs collapsed to
// one space, and where each of its runes starts and ends in the original.
type normalized struct {
	runes      []rune
	start, end []int // byte offsets in the original
}

func normalize(text string) normalized {
	var n normalized
	space := false
	for i, r := range text {
		size := len(string(r))
		if unicode.IsSpace(r) || r == ' ' {
			if space || len(n.runes) == 0 {
				if space {
					n.end[len(n.end)-1] = i + size
				}
				continue
			}
			space = true
			n.runes = append(n.runes, ' ')
			n.start = append(n.start, i)
			n.end = append(n.end, i+size)
			continue
		}
		space = false
		n.runes = append(n.runes, normRune(r))
		n.start = append(n.start, i)
		n.end = append(n.end, i+size)
	}
	return n
}

// normClaim is a flag folded for matching: normalized, trimmed of spaces and
// of the end punctuation a checker adds or drops at will.
func normClaim(claim string) []rune {
	n := normalize(claim).runes
	trim := func(r rune) bool { return r == ' ' || r == '.' || r == ',' || r == ';' || r == ':' || r == '…' }
	for len(n) > 0 && trim(n[0]) {
		n = n[1:]
	}
	for len(n) > 0 && trim(n[len(n)-1]) {
		n = n[:len(n)-1]
	}
	return n
}

// indexRunes is the first index of sub in s, or -1.
func indexRunes(s, sub []rune) int {
	if len(sub) == 0 || len(sub) > len(s) {
		return -1
	}
outer:
	for i := 0; i+len(sub) <= len(s); i++ {
		for j, r := range sub {
			if s[i+j] != r {
				continue outer
			}
		}
		return i
	}
	return -1
}

// locateClaim returns the byte range of claim in text, ok=false when it is
// not there even after folding quotes, dashes, ё, case and whitespace.
func locateClaim(text, claim string) (start, end int, ok bool) {
	n := normalize(text)
	c := normClaim(claim)
	i := indexRunes(n.runes, c)
	if i < 0 {
		return 0, 0, false
	}
	return n.start[i], n.end[i+len(c)-1], true
}

// containsClaim reports whether claim occurs in text (see locateClaim).
func containsClaim(text, claim string) bool {
	_, _, ok := locateClaim(text, claim)
	return ok
}

// sentenceClosers may follow a sentence's end mark before the space.
const sentenceClosers = `»"”’)`

// sentenceEndAt reports whether the rune at byte i of text ends a sentence,
// and where the sentence (with its closing quotes or bracket) ends. A mark
// ends a sentence only when whitespace or the end of the text follows it and
// the next word (past an opening quote or bracket) does not start with a
// lower-case letter: "3.5" and «т. е.» do not end one.
func sentenceEndAt(text string, i int) (end int, ok bool) {
	r, size := utf8.DecodeRuneInString(text[i:])
	if r != '.' && r != '!' && r != '?' && r != '…' {
		return 0, false
	}
	j := i + size
	for j < len(text) {
		c, sz := utf8.DecodeRuneInString(text[j:])
		if !strings.ContainsRune(sentenceClosers, c) {
			break
		}
		j += sz
	}
	if j == len(text) {
		return j, true
	}
	if c, _ := utf8.DecodeRuneInString(text[j:]); !unicode.IsSpace(c) {
		return 0, false
	}
	after := strings.TrimLeft(text[j:], " \t\u00a0")
	if after == "" || after[0] == '\n' {
		return j, true
	}
	after = strings.TrimLeft(after, `«"„“(`)
	if first, _ := utf8.DecodeRuneInString(after); unicode.IsLower(first) {
		return 0, false
	}
	return j, true
}

// sentenceBounds widens [start, end) to the whole sentence(s) it touches,
// never past a line break (a paragraph or a bullet is its own unit).
func sentenceBounds(text string, start, end int) (int, int) {
	// Back to just after the previous sentence's end, or the line start.
	from := strings.LastIndexByte(text[:start], '\n') + 1
	for i := start - 1; i >= from; i-- {
		if text[i]&0xC0 == 0x80 {
			continue // inside a multi-byte rune
		}
		if e, ok := sentenceEndAt(text, i); ok && e <= start {
			from = e
			break
		}
	}
	// Forward to the end of the sentence the claim ends in, or the line end.
	to := len(text)
	if nl := strings.IndexByte(text[end:], '\n'); nl >= 0 {
		to = end + nl
	}
	for i := max(end-1, start); i < to; i++ {
		if text[i]&0xC0 == 0x80 {
			continue
		}
		if e, ok := sentenceEndAt(text, i); ok && e >= end {
			to = e
			break
		}
	}
	return from, to
}

var (
	lineSpacesRe = regexp.MustCompile(`[ \t\x{a0}]{2,}`)
	blankLinesRe = regexp.MustCompile(`\n{3,}`)
)

// dropClaimSentences removes from text every sentence that carries one of
// claims, and reports how many claims it removed and the ones it could not
// find (those stay in the text).
// A paragraph left empty goes with its blank line. The caller decides what a
// claim that cannot be located means; nothing here guesses at a paraphrase.
func dropClaimSentences(text string, claims []string) (out string, dropped int, missing []string) {
	type span struct{ from, to int }
	var spans []span
	for _, c := range claims {
		start, end, ok := locateClaim(text, c)
		if !ok {
			missing = append(missing, c)
			continue
		}
		from, to := sentenceBounds(text, start, end)
		spans = append(spans, span{from, to})
		dropped++
	}
	if len(spans) == 0 {
		return text, 0, missing
	}
	// Merge overlapping spans, then cut from the end so offsets stay valid.
	for i := 1; i < len(spans); i++ {
		for j := i; j > 0 && spans[j].from < spans[j-1].from; j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
	merged := []span{spans[0]}
	for _, s := range spans[1:] {
		last := &merged[len(merged)-1]
		if s.from <= last.to {
			last.to = max(last.to, s.to)
			continue
		}
		merged = append(merged, s)
	}
	for i := len(merged) - 1; i >= 0; i-- {
		text = text[:merged[i].from] + text[merged[i].to:]
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(lineSpacesRe.ReplaceAllString(l, " "))
	}
	out = strings.TrimSpace(blankLinesRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	return out, dropped, missing
}
