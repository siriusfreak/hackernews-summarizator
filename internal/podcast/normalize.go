package podcast

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ForSpeech is the deterministic last pass over one turn before TTS. Every
// step removes something the synthesizer was measured to read aloud or to
// stumble on (r2 normalizer rules 1–9):
//
//  1. compose ё/й, drop combining accents (U+0301 raised CER from 0.011 to
//     0.056–0.155 on the German-tuned model), soft hyphens and zero-width
//     characters. The Russian model does follow U+0301, but its tts-ru-prep
//     sidecar puts RUAccent's marks into every request itself and lets marks
//     already in the text win; the writer's marks would be unchecked guesses,
//     so they go here too and the sidecar re-marks the text. Homographs are
//     kept out of the script by the writer's rules instead;
//  2. flatten newlines/tabs; drop a leading speaker label — only A/B/А/В/Б or
//     «Ведущая/Ведущий», because a generic "Word:" rule would delete real
//     openings like «Возражение: …» (host names are stripped by the Writer,
//     which knows them);
//  3. markdown: headings (+2 s of noise), bullets, «1.» numbering (read as
//     «один»), [text](url) links, bold/italic markers (** caused gibberish in
//     2 of 6), backticks;
//  4. HTML/SSML tags (<break> read aloud 6 of 6), [bracketed] notes and
//     stage directions in *…* or (…) (read aloud 17 of 18);
//  5. URLs (letter garbage, +8 s). Bare domains are left for the script gates:
//     they cannot be transcribed deterministically;
//  6. emoji (+1.4 s gap) and arrows; # and @ before words;
//  7. т. е. / и т. д. / и т. п. / т. к. / в т. ч. / и др. / т. н. spelled out
//     (read letter by letter 18 of 18);
//  8. "/" between words → «или», "&" → «и», stray ~ ^ | \ { } = < > dropped;
//  9. punctuation for prosody: the model ignores dashes (0 s pause vs 0.24 s
//     for a comma), so a spaced dash becomes a comma — except between two
//     number words, which is a range («двадцать-тридцать»); parentheses
//     become commas (same CER, 0.6 s shorter); "..." → "…"; "!!", "??", "?!"
//     collapse; straight and curly quotes are dropped (harmless either way).
//
// ForSpeech is idempotent.
func ForSpeech(text string) string {
	s := composeCyrillic(text)
	s = strings.Map(dropInvisible, s)

	// Step 3's line-anchored markdown is applied per line before step 2
	// flattens them, so a bullet on the second line is still a bullet.
	lines := strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s), "\n")
	for i, l := range lines {
		l = fsHeadingRe.ReplaceAllString(l, "")
		l = fsBulletRe.ReplaceAllString(l, "")
		l = fsNumberingRe.ReplaceAllString(l, "")
		lines[i] = l
	}
	s = strings.Join(lines, " ")
	s = strings.ReplaceAll(s, "\t", " ")

	s = fsLinkRe.ReplaceAllString(s, "$1")
	// Stage directions go before the emphasis markers disappear: *смеётся*
	// must vanish, not turn into a spoken «смеётся».
	s = fsStageRe.ReplaceAllString(s, " ")
	s = fsSquareRe.ReplaceAllString(s, " ")
	s = fsTagRe.ReplaceAllString(s, " ")
	s = fsURLRe.ReplaceAllString(s, " ")

	s = strings.NewReplacer("**", "", "__", "", "`", "", "*", "").Replace(s)
	s = fsUnderscoreWrapRe.ReplaceAllString(s, "$1$2$3")
	s = strings.ReplaceAll(s, "_", " ")

	s = strings.Map(func(r rune) rune {
		if isEmojiOrArrow(r) {
			return ' '
		}
		return r
	}, s)
	s = fsHashAtRe.ReplaceAllString(s, "$1")
	s = strings.NewReplacer("#", " ", "@", " ").Replace(s)

	s = expandContractions(s)

	for i := 0; i < 3 && fsSlashRe.MatchString(s); i++ {
		s = fsSlashRe.ReplaceAllString(s, "$1 или $2")
	}
	s = strings.NewReplacer("/", " ", "&", " и ", "~", " ", "^", " ", "|", " ", `\`, " ",
		"{", " ", "}", " ", "=", " ", "<", " ", ">", " ").Replace(s)

	s = strings.NewReplacer(`"`, "", "“", "", "”", "", "„", "").Replace(s)
	s = fsEllipsisRe.ReplaceAllString(s, "…")
	s = fsCollapseSpaces(s)
	s = stripSpeechLabel(s)
	s = replaceDashes(s)
	s = fsParenRe.ReplaceAllString(s, ", $1,")
	s = strings.NewReplacer("(", " ", ")", " ").Replace(s)
	s = tidyPunctuation(s)
	return s
}

var (
	fsHeadingRe        = regexp.MustCompile(`^\s*#{1,6}\s*`)
	fsBulletRe         = regexp.MustCompile(`^\s*[-*•+–]\s+`)
	fsNumberingRe      = regexp.MustCompile(`^\s*\d+[.)]\s+`)
	fsLinkRe           = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	fsStageRe          = regexp.MustCompile(`(?i)(?:\*[^*]{0,60}|\([^()]{0,60}|\[[^\]]{0,60})(?:сме[её]тся|смеются|смех|хохоч|пауза|вздыха|усмеха|улыба|хихика|кашля|музыка|аплодисмент|ш[её]пот|шепчет|вздох)[^*()\[\]]{0,60}[*)\]]`)
	fsSquareRe         = regexp.MustCompile(`\[[^\]]{0,60}\]`)
	fsTagRe            = regexp.MustCompile(`<[^>]{1,200}>`)
	fsURLRe            = regexp.MustCompile(`(?i)(?:https?://|www\.)\S+`)
	fsUnderscoreWrapRe = regexp.MustCompile(`(^|[^\p{L}\p{N}])_([^_]+)_([^\p{L}\p{N}]|$)`)
	fsHashAtRe         = regexp.MustCompile(`[#@]+(\p{L})`)
	fsSlashRe          = regexp.MustCompile(`(\p{L})\s*/\s*(\p{L})`)
	fsEllipsisRe       = regexp.MustCompile(`\.{3,}|…+`)
	fsParenRe          = regexp.MustCompile(`\(\s*([^()]*?)\s*\)`)
	fsLabelRe          = regexp.MustCompile(`^\s*(?i:[abабв]|host [ab]|ведущая|ведущий)\s*[:：]\s+`)
	fsDashRe           = regexp.MustCompile(`\s*—\s*|\s+[–-]\s+`)
	fsLeadDashRe       = regexp.MustCompile(`^\s*[—–-]\s*`)
	fsSpacesRe         = regexp.MustCompile(`\s+`)
)

// composeCyrillic is the part of Unicode NFC that matters for Russian TTS:
// a decomposed ё (е + U+0308) or й (и + U+0306) would otherwise reach the model
// as two symbols. The standard library has no NFC and the module takes no new
// dependencies for four letters.
func composeCyrillic(s string) string {
	if !strings.ContainsAny(s, "\u0308\u0306") {
		return s
	}
	return strings.NewReplacer(
		"е\u0308", "ё", "Е\u0308", "Ё",
		"и\u0306", "й", "И\u0306", "Й",
	).Replace(s)
}

func dropInvisible(r rune) rune {
	switch {
	case r == 0x0301, r == 0x0300, r == 0x00AD, r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF:
		return -1
	}
	return r
}

// contractions are matched case-insensitively with optional spaces after the
// dots, longest first.
// canEnd marks the ones that often close a sentence: their dot then doubles
// as the full stop.
var contractions = []struct {
	re     *regexp.Regexp
	full   string
	canEnd bool
}{
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(в\s*т\.\s*ч\.)`), "в том числе", false},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(и\s*т\.\s*д\.)`), "и так далее", true},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(и\s*т\.\s*п\.)`), "и тому подобное", true},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(т\.\s*е\.)`), "то есть", false},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(т\.\s*к\.)`), "так как", false},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(т\.\s*н\.)`), "так называемый", false},
	{regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(и\s*др\.)`), "и другие", true},
}

// expandContractions spells out the fixed contractions. One that can end a
// sentence keeps a period when it does, so «…и т. д. Потом» stays two
// sentences, while «т. е. Гугл» becomes «то есть Гугл».
func expandContractions(s string) string {
	for _, c := range contractions {
		locs := c.re.FindAllStringSubmatchIndex(s, -1)
		if len(locs) == 0 {
			continue
		}
		var b strings.Builder
		last := 0
		for _, loc := range locs {
			start, end := loc[4], loc[5]
			b.WriteString(s[last:start])
			full := c.full
			if r, _ := utf8.DecodeRuneInString(s[start:end]); unicode.IsUpper(r) {
				full = upperFirstRune(full)
			}
			b.WriteString(full)
			if c.canEnd && contractionEndsSentence(s[end:]) {
				b.WriteString(".")
			}
			last = end
		}
		b.WriteString(s[last:])
		s = b.String()
	}
	return s
}

// contractionEndsSentence reports whether the text after a contraction's final dot means
// that dot also closed the sentence: end of text, or a capital letter next.
func contractionEndsSentence(rest string) bool {
	t := strings.TrimLeft(rest, " \t")
	if t == "" {
		return true
	}
	if len(t) == len(rest) {
		return false // no space: the dot was followed by punctuation or a word
	}
	r, _ := utf8.DecodeRuneInString(t)
	return unicode.IsUpper(r)
}

// stripSpeechLabel removes generic speaker labels («A:», «Ведущая:») from the
// start; labels are read aloud in 5 of 6 clips.
func stripSpeechLabel(s string) string {
	for i := 0; i < 3; i++ {
		t := fsLabelRe.ReplaceAllString(s, "")
		if t == s {
			break
		}
		s = t
	}
	return s
}

// replaceDashes turns spaced dashes (and any em dash) into commas, except a
// dash between two number words, which is a range the writer should have said
// as «от X до Y» and must not become a list.
func replaceDashes(s string) string {
	s = fsLeadDashRe.ReplaceAllString(s, "")
	locs := fsDashRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		before, after := fsWordBefore(s[:loc[0]]), fsWordAfter(s[loc[1]:])
		switch {
		case before == "" || after == "":
			b.WriteString(" ") // a dash at an edge or next to punctuation carries no pause of its own
		case isRangeNumberWord(before) && isRangeNumberWord(after):
			b.WriteString("-")
		default:
			b.WriteString(", ")
		}
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func fsWordBefore(s string) string {
	s = strings.TrimRightFunc(s, unicode.IsSpace)
	i := strings.LastIndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
	return s[i+1:]
}

func fsWordAfter(s string) string {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	if i := strings.IndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) }); i >= 0 {
		return s[:i]
	}
	return s
}

// rangeNumberWordRe recognises Russian cardinal and ordinal number words in any
// case; it only decides whether a dash between two words is a range.
var rangeNumberWordRe = regexp.MustCompile(`^(?:ноль|нол[яюе]м?|полтор\p{L}*|одн?\p{L}{0,4}|дв[аеу]\p{L}{0,3}|дв[её]х|оба|обе|тр[иеёо]\p{L}{0,4}|четыр\p{L}*|четв[её]рт\p{L}*|пят\p{L}*|шест\p{L}*|сем[иь]\p{L}*|седьм\p{L}*|восем\p{L}*|восьм\p{L}*|девят\p{L}*|десят\p{L}*|\p{L}+надцат\p{L}*|двадцат\p{L}*|тридцат\p{L}*|сорок\p{L}*|пятьдесят\p{L}*|шестьдесят\p{L}*|семьдесят\p{L}*|восемьдесят\p{L}*|девяност\p{L}*|сто|ста|сотн\p{L}*|тысяч\p{L}*|миллион\p{L}*|миллиард\p{L}*|перв\p{L}*|втор\p{L}*|трет\p{L}*)$`)

func isRangeNumberWord(w string) bool {
	return rangeNumberWordRe.MatchString(strings.ToLower(w))
}

var (
	fsSpaceBeforePunctRe = regexp.MustCompile(`\s+([,.!?…;:])`)
	fsCommaRunRe         = regexp.MustCompile(`,(?:\s*,)+`)
	fsCommaBeforeEndRe   = regexp.MustCompile(`,\s*([.!?…;:])`)
	fsEndBeforeCommaRe   = regexp.MustCompile(`([.!?…;:])\s*,`)
	fsBangsRe            = regexp.MustCompile(`!{2,}`)
	fsQuestionsRe        = regexp.MustCompile(`\?{2,}`)
	fsMixedRe            = regexp.MustCompile(`(?:\?!|!\?)[?!]*`)
	fsLeadPunctRe        = regexp.MustCompile(`^[\s,;:.]+`)
)

func tidyPunctuation(s string) string {
	s = fsCollapseSpaces(s)
	for i := 0; i < 3; i++ {
		prev := s
		s = fsSpaceBeforePunctRe.ReplaceAllString(s, "$1")
		s = fsCommaRunRe.ReplaceAllString(s, ",")
		s = fsCommaBeforeEndRe.ReplaceAllString(s, "$1")
		s = fsEndBeforeCommaRe.ReplaceAllString(s, "$1")
		s = fsMixedRe.ReplaceAllString(s, "?")
		s = fsBangsRe.ReplaceAllString(s, "!")
		s = fsQuestionsRe.ReplaceAllString(s, "?")
		s = fsLeadPunctRe.ReplaceAllString(s, "")
		s = strings.TrimRight(s, " ,;:")
		if s == prev {
			break
		}
	}
	return strings.TrimSpace(s)
}

func fsCollapseSpaces(s string) string {
	return strings.TrimSpace(fsSpacesRe.ReplaceAllString(s, " "))
}

func upperFirstRune(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// Chunk sizing, measured on the in-cluster TTS: runaways were 1 in 348 for
// chunks of 150–400 runes; about 2037 tokens of context cap a request, which a
// slow outlier reaches near 965 characters, so 600 is the safe ceiling; single
// short utterances («Ага.», «Хм.») ran away or were misread, so a piece under
// ~40 runes is merged into a neighbour whenever the ceiling allows.
//
// The Russian model keeps the same sizes. Its context leaves 1939 output
// tokens for albus865 and 1934 for the ruls-2826 clone (the reference takes
// 114 tokens of prompt), ~155 s or 1,500–1,700 runes, so the context does not
// bind; losing text does: no take lost any up to 576 runes (ruls-2826) or 800
// (albus865), 1 of 4 did at 800 (ruls-2826), and 27 of 51 from 1,000 up
// skipped sentences. 600 stays the ceiling, never above 800.
const (
	ChunkTargetRunes = 400
	ChunkMaxRunes    = 600
	chunkMinRunes    = 40
)

// Chunks splits a cleaned turn into TTS requests. maxRunes is the hard ceiling
// (the renderer passes ChunkMaxRunes); pieces are packed from whole sentences
// up to min(ChunkTargetRunes, maxRunes), a sentence longer than that is split
// at «;», «:» and «,» and only then between words, never inside a word. A piece
// shorter than ~40 runes is merged with a neighbour if the result stays within
// maxRunes. Whitespace is normalized to single spaces; joining the pieces with
// a space gives back the input's words. Never returns empty pieces (nil for an
// empty turn). A single word longer than maxRunes is returned whole.
func Chunks(text string, maxRunes int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if maxRunes <= 0 {
		maxRunes = ChunkMaxRunes
	}
	target := min(ChunkTargetRunes, maxRunes)

	var units []string
	for _, sent := range splitWordsAfter(words, wordEndsSentence) {
		if s := strings.Join(sent, " "); utf8.RuneCountInString(s) <= target {
			units = append(units, s)
			continue
		}
		for _, clause := range splitWordsAfter(sent, wordEndsClause) {
			if s := strings.Join(clause, " "); utf8.RuneCountInString(s) <= target {
				units = append(units, s)
				continue
			}
			units = append(units, clause...) // word by word; packing re-joins them
		}
	}

	chunks := packChunkUnits(units, target)
	return mergeShortChunks(chunks, maxRunes)
}

// packChunkUnits greedily joins consecutive units while the result fits limit.
func packChunkUnits(units []string, limit int) []string {
	var out []string
	cur, curLen := "", 0
	for _, u := range units {
		n := utf8.RuneCountInString(u)
		switch {
		case cur == "":
			cur, curLen = u, n
		case curLen+1+n <= limit:
			cur += " " + u
			curLen += 1 + n
		default:
			out = append(out, cur)
			cur, curLen = u, n
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// mergeShortChunks folds a piece under chunkMinRunes into the next piece
// (an interjection belongs with what follows it), else into the previous one,
// as long as the merged piece stays within limit.
func mergeShortChunks(chunks []string, limit int) []string {
	for changed := true; changed && len(chunks) > 1; {
		changed = false
		for i := 0; i < len(chunks); i++ {
			n := utf8.RuneCountInString(chunks[i])
			if n >= chunkMinRunes {
				continue
			}
			if i+1 < len(chunks) && n+1+utf8.RuneCountInString(chunks[i+1]) <= limit {
				chunks[i+1] = chunks[i] + " " + chunks[i+1]
				chunks = append(chunks[:i], chunks[i+1:]...)
				changed = true
				break
			}
			if i > 0 && utf8.RuneCountInString(chunks[i-1])+1+n <= limit {
				chunks[i-1] += " " + chunks[i]
				chunks = append(chunks[:i], chunks[i+1:]...)
				changed = true
				break
			}
		}
	}
	return chunks
}

// splitWordsAfter cuts a word list after every word for which end reports true.
func splitWordsAfter(words []string, end func(string) bool) [][]string {
	var out [][]string
	start := 0
	for i, w := range words {
		if end(w) {
			out = append(out, words[start:i+1])
			start = i + 1
		}
	}
	if start < len(words) {
		out = append(out, words[start:])
	}
	return out
}

// sentenceClosers may follow the final punctuation of a sentence: «Ура!»
const sentenceClosers = `»"')]”’`

func wordEndsSentence(word string) bool {
	w := strings.TrimRight(word, sentenceClosers)
	return strings.HasSuffix(w, ".") || strings.HasSuffix(w, "!") || strings.HasSuffix(w, "?") || strings.HasSuffix(w, "…")
}

func wordEndsClause(word string) bool {
	w := strings.TrimRight(word, sentenceClosers)
	return wordEndsSentence(word) || strings.HasSuffix(w, ",") || strings.HasSuffix(w, ";") || strings.HasSuffix(w, ":")
}

// Sentences splits text into sentences at [.!?…] (optionally followed by a
// closing quote or bracket) plus whitespace. Whitespace inside a sentence is
// collapsed. The renderer uses it to re-split a chunk that keeps failing.
func Sentences(text string) []string {
	var out []string
	for _, g := range splitWordsAfter(strings.Fields(text), wordEndsSentence) {
		out = append(out, strings.Join(g, " "))
	}
	return out
}
