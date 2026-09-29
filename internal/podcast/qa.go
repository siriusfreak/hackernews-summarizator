package podcast

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Chunk quality thresholds, measured on the in-cluster Qwen3-TTS voices
// (r1-voices, r3-mechanics). The token checks (Truncated, Runaway) live in
// the tts client; these need the trimmed audio or the transcript.
const (
	// minRunesPerSec catches the "drawn-out" renders at 0.33–0.6× normal
	// speed (the voices' median is ~15 runes/s, 0.6× of it ~9). Below
	// rateCheckMinRunes a chunk is too short for its rate to mean anything.
	minRunesPerSec    = 9.0
	maxRunesPerSec    = 22.0
	rateCheckMinRunes = 40
	// maxStall: on normal trimmed chunks the longest internal pause never
	// exceeded 1.71 s; a longer hole is the model stalling mid-chunk.
	maxStall = 2 * time.Second

	// minRecall: whisper must hear at least this share of the chunk's
	// content words. acceptRecall is the floor for keeping the least-bad
	// candidate when every attempt failed some check.
	minRecall    = 0.75
	acceptRecall = 0.5
	// maxLeadIn / maxTailOut: non-speech before the first or after the last
	// recognised word (moans, hums, up to 11 s measured) that the energy trim
	// cannot tell from speech.
	maxLeadIn  = 1.2 // seconds
	maxTailOut = 1.5 // seconds

	// recallPrefix: a content word counts as heard when a transcript word
	// starts with its first recallPrefix letters, so case endings whisper
	// hears differently do not count as misses.
	recallPrefix   = 5
	recallMinRunes = 4
)

// Rejection reasons, the keys of RenderStats.Rejected.
const (
	reasonError     = "error"     // the server answered with an error or unusable body
	reasonTruncated = "truncated" // hit max_new_tokens or the context: audio is cut off
	reasonRunaway   = "runaway"   // far more tokens than the text warrants
	reasonNoSpeech  = "no_speech" // nothing above the trim threshold
	reasonSlow      = "slow"      // drawn out
	reasonFast      = "fast"      // too fast to be the whole text
	reasonStall     = "stall"     // an internal silence over maxStall
	reasonRecall    = "recall"    // whisper did not hear enough of the text
	reasonLateStart = "late_start"
	reasonEarlyEnd  = "early_end"
)

// numeralStems start the number words whisper writes as digits ("двадцать
// пять" → "25"), so they can never match and would count as misses. The list
// is deliberately greedy (it also skips "семинар", "вторник"): a skipped word
// only lowers the metric's sensitivity a little, a false miss rejects a good
// render.
var numeralStems = []string{
	"ноль", "нол", "один", "одна", "одно", "одни", "одног", "одной", "одном", "одну",
	"двух", "двум", "двое", "двад", "двен", "двес", "двумя", "полтор", "половин",
	"трех", "трем", "трое", "трид", "трин", "трис", "трет",
	"четыр", "четв", "пять", "пяти", "пятн", "пятьд", "пятис", "пятью",
	"шест", "семь", "семи", "семн", "седьм", "восем", "восьм", "девят", "девян",
	"десят", "сорок", "сотн", "сотен", "тысяч", "милли", "процент", "перв", "втор",
	"дюжин",
}

// contentWords are the words of text whisper is expected to hear back:
// lowercase, ё→е, Cyrillic only, at least recallMinRunes letters, excluding
// number words and words capitalised mid-sentence (brand transcriptions such
// as «Гитхаб», which whisper writes in Latin).
func contentWords(text string) []string {
	var out []string
	sentenceStart := true
	for _, field := range strings.Fields(text) {
		runs := letterRuns(field)
		for i, w := range runs {
			if unicode.IsUpper([]rune(w)[0]) && !(sentenceStart && i == 0) {
				continue
			}
			if !isCyrillicWord(w) || utf8.RuneCountInString(w) < recallMinRunes {
				continue
			}
			w = foldWord(w)
			if isNumeralWord(w) {
				continue
			}
			out = append(out, w)
		}
		// A bare dash or quote between sentences does not start a new one.
		if len(runs) > 0 || endsSentence(field) {
			sentenceStart = endsSentence(field)
		}
	}
	return out
}

// heardWords is the transcript side: every letter run, folded the same way.
func heardWords(text string) []string {
	runs := letterRuns(text)
	for i, w := range runs {
		runs[i] = foldWord(w)
	}
	return runs
}

// contentRecall is the share of text's content words that the transcript
// contains (matching on the first recallPrefix letters). A text with no
// content words — a short interjection — cannot be checked and scores 1.
func contentRecall(text, transcript string) float64 {
	want := contentWords(text)
	if len(want) == 0 {
		return 1
	}
	got := heardWords(transcript)
	hit := 0
	for _, w := range want {
		p := prefixRunes(w, recallPrefix)
		for _, g := range got {
			if strings.HasPrefix(g, p) {
				hit++
				break
			}
		}
	}
	return float64(hit) / float64(len(want))
}

// letterRuns splits s into maximal runs of letters («из-за» → из, за).
func letterRuns(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
}

func foldWord(w string) string {
	return strings.ReplaceAll(strings.ToLower(w), "ё", "е")
}

func isCyrillicWord(w string) bool {
	for _, r := range w {
		if !unicode.Is(unicode.Cyrillic, r) {
			return false
		}
	}
	return w != ""
}

func isNumeralWord(w string) bool {
	for _, stem := range numeralStems {
		if strings.HasPrefix(w, stem) {
			return true
		}
	}
	return false
}

// endsSentence reports whether a whitespace-separated field closes a
// sentence, looking through closing quotes and brackets («…».).
func endsSentence(field string) bool {
	f := strings.TrimRight(field, sentenceClosers)
	if f == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(f)
	return r == '.' || r == '!' || r == '?' || r == '…'
}

func prefixRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
