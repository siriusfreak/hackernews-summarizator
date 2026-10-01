package podcast

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"hackernews-summarizator/internal/tts"
)

// Chunk quality thresholds. The token counts come from the tts client; the
// rest need the trimmed audio or the transcript. Each TTS model gets the
// thresholds measured on it (QAProfile); the ones below held on both.
//
// German-tuned 0.6B CustomVoice (vivian/aiden): r1-voices, r3-mechanics.
// Native Russian 1.7B Base + ru-stress LoRA (albus865 and the ruls-2826
// clone): ru/measure, 1,771 requests — 154 real chunks × 2 takes per voice,
// 80 short or odd inputs, long inputs of 345–2,500 runes — every take trimmed,
// levelled and transcribed like the renderer does.
const (
	// minRunesPerSec catches the "drawn-out" renders at 0.33–0.6× normal
	// speed (the German voices' median is ~15 runes/s, 0.6× of it ~9). The
	// Russian model never drawled in 1,771 requests (slowest good take 10.5
	// runes/s, p1 11.2), and text full of digits or acronyms reads at 8.3–8.8,
	// so the bound stays at 9. Below rateCheckMinRunes a chunk is too short
	// for its rate to mean anything.
	minRunesPerSec    = 9.0
	rateCheckMinRunes = 40
	// maxStall: on normal trimmed chunks the longest internal pause never
	// exceeded 1.71 s (German) or 1.74 s (Russian, ruls-2826; albus865 1.52);
	// a longer hole is the model stalling mid-chunk.
	maxStall = 2 * time.Second

	// minRecall: whisper must hear at least this share of the chunk's
	// content words. acceptRecall is the floor for keeping the least-bad
	// candidate when every attempt failed some check.
	minRecall    = 0.75
	acceptRecall = 0.5
	// maxLeadIn / maxTailOut: non-speech before the first or after the last
	// recognised word (moans, hums, up to 11 s measured on the German model)
	// that the energy trim cannot tell from speech. The Russian model has
	// none: whisper's first word starts at 0.00 s in ≥ 99% of takes, and
	// neither rule fired on ~1,650 takes; they stay as safety nets.
	maxLeadIn  = 1.2 // seconds
	maxTailOut = 1.5 // seconds

	// recallPrefix: a content word counts as heard when a transcript word
	// starts with its first recallPrefix letters, so case endings whisper
	// hears differently do not count as misses.
	recallPrefix   = 5
	recallMinRunes = 4

	// tailWords / tailMinHeard: the tail check (QAProfile.tailCheck) rejects
	// a take where whisper heard fewer than tailMinHeard of the text's last
	// tailWords content words — the model stopped early and dropped the last
	// clause — or where the last content word is missing and the transcript
	// ends on one of the two before it: the model stopped one word or phrase
	// short («…по факту» for «…по факту использования»), which costs a single
	// miss and leaves 2 of the 3 heard.
	tailWords    = 3
	tailMinHeard = 2
)

// Profile names: the values of TTS_PROFILE.
const (
	// ProfileRussian is the native Russian model (Qwen3-TTS 12Hz 1.7B Base +
	// ru-stress LoRA behind the tts-ru-prep sidecar, stack qwen3-tts-ru).
	ProfileRussian = "ru"
	// ProfileGerman is the German-tuned Qwen3-TTS 0.6B CustomVoice speaking
	// Russian (stack qwen3-tts, voices vivian and aiden).
	ProfileGerman = "de"
)

// QAProfile is the part of the per-take policy that differs between the TTS
// models, each value measured on its model. Pick one with QAProfileFor.
type QAProfile struct {
	name string

	// maxRunesPerSec: faster than this the take cannot be the whole text.
	maxRunesPerSec float64

	// A take is a runaway when its tokens exceed runawayBase +
	// runawayPerRune·runes: drawn-out vowels, babble, long stalls.
	runawayBase, runawayPerRune float64

	// minRecallMisses: recall under minRecall rejects a take only when at
	// least this many content words were missed.
	minRecallMisses int

	// tailCheck turns on the tail check (tailWords, tailMinHeard).
	tailCheck bool

	// skipBrandWords leaves the words of brandDictionary's transcriptions out
	// of the content words wherever they stand: whisper writes «Клод» as
	// "Claude" even at the start of a sentence, where the capitalisation rule
	// cannot skip it.
	skipBrandWords bool

	// pitch: per voice (lower-case tts.Voice name), the band of per-take
	// median F0 its good takes stay in. A take outside it has drifted toward
	// the other host's voice (reasonVoice). A voice without a band is not
	// checked.
	pitch map[string]pitchBand
}

// pitchBand bounds a voice's per-take median F0 (audio.MedianPitch); a zero
// bound is not checked.
type pitchBand struct{ minHz, maxHz float64 }

// outside reports a measured median outside the band. A take with no voiced
// frame (hz 0) cannot be checked.
func (b pitchBand) outside(hz float64) bool {
	return hz > 0 && ((b.minHz > 0 && hz < b.minHz) || (b.maxHz > 0 && hz > b.maxHz))
}

// voiceBand returns the pitch band of voice, if the profile has one.
func (p QAProfile) voiceBand(voice tts.Voice) (pitchBand, bool) {
	b, ok := p.pitch[strings.ToLower(voice.Name)]
	return b, ok
}

var (
	// qaRussian: measured on albus865 and ruls-2826, 308 takes each of the 154
	// chunks of two real episodes, plus short, odd and long inputs.
	qaRussian = QAProfile{
		name: ProfileRussian,
		// Good takes of ≥ 40 runes peak at 19.4 runes/s (albus865; p99 18.5)
		// and 18.0 (ruls-2826; p99 17.8); under 40 runes at 18.2. The takes
		// that skipped text on long inputs ran at 19.4–24.0: 21 catches 14
		// of those 24 (22 caught 11) and flags 0 good takes of either voice.
		maxRunesPerSec: 21.0,
		// No runaway in 1,771 requests, «Да.» and «Хм.» included (≤ 19 tokens
		// for ≤ 11 runes). Real chunks use 0.85–0.87 tokens per rune (p99
		// 1.14, max 1.30). 25 + 1.3·runes flags 0 of 816 takes of the two
		// voices, ≥ 9 tokens above the worst short take and ≥ 22 above any
		// real chunk; the German rule is merely looser.
		runawayBase:    25,
		runawayPerRune: 1.3,
		// The model's main defect is stopping early and dropping the last
		// word, clause or sentence (10 of 616 takes); recall < 0.75 caught
		// only 1 of them. With brand words skipped, recall needing ≥ 2
		// misses, and the tail check (its end-alignment rule included), the
		// voices reject 4 (albus865) and 6 (ruls-2826) of 308 takes, every
		// one a real defect: 10 of 10 caught, 0 false positives on 616 takes;
		// 1 of 80 on a set of brand-heavy sentences, whisper writing «Touch»
		// for «точь-в-точь». (Without the end-alignment rule two ruls-2826
		// takes that lost only «использования» or «уже не остановить» pass:
		// 1 miss each, 2 of the last 3 words heard.)
		minRecallMisses: 2,
		tailCheck:       true,
		skipBrandWords:  true,
		// Pitch bands for takes of ≥ rateCheckMinRunes runes, in
		// audio.MedianPitch's terms (within 1.8 Hz SD of Praat on 308
		// takes). The cloned ruls-2826 now and then lifts a whole take into
		// a much higher register, toward Марина: 1 of its 40 lines in the
		// 2026-09-29 episode, at 211 Hz (ECAPA 0.54 Олег / 0.50 Марина,
		// every other line ≥ 0.34 apart; a 999-rune input, past the chunk
		// limit, ran at 206 Hz too). Its 350 other measured takes — real
		// chunks, odd and long inputs, the episode's other lines, 12
		// retakes of that line — run 108–194 Hz. A lower pitch is no drift
		// toward Марина, so the male voice has only a ceiling. albus865's
		// 428 run 198–342 Hz; its floor would catch the mirror drift, never
		// seen. Neither bound flags a measured take. A rejected take costs
		// one more request, and one outside its band is still kept as a last
		// resort, ranked after every take inside it.
		pitch: map[string]pitchBand{
			"ref:ruls-2826": {maxHz: 200},
			"albus865":      {minHz: 190},
		},
	}

	// qaGerman: the thresholds the 0.6B CustomVoice model was tuned with.
	qaGerman = QAProfile{
		name:           ProfileGerman,
		maxRunesPerSec: 22.0,
		// Grid-searched over 523 labelled requests: 0.6% false positives, 11
		// of 14 bad outputs caught; the misses are short "Да/Хм" drawls under
		// 35 tokens.
		runawayBase:     30,
		runawayPerRune:  1.8,
		minRecallMisses: 1,
	}
)

// QAProfileFor returns the QA profile of a TTS model by its TTS_PROFILE name.
func QAProfileFor(name string) (QAProfile, error) {
	switch name {
	case ProfileRussian:
		return qaRussian, nil
	case ProfileGerman:
		return qaGerman, nil
	}
	return QAProfile{}, fmt.Errorf("unknown TTS profile %q (want %q or %q)", name, ProfileRussian, ProfileGerman)
}

// Name is the profile's TTS_PROFILE name.
func (p QAProfile) Name() string { return p.name }

// runaway reports a generation far longer than the text warrants.
func (p QAProfile) runaway(tokens, runes int) bool {
	return float64(tokens) > p.runawayBase+p.runawayPerRune*float64(runes)
}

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
	reasonTail      = "tail"      // whisper did not hear the text's last words: the model stopped early
	reasonVoice     = "voice"     // the take's pitch left its voice's band: the cloned voice drifted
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

// brandWords are the folded Cyrillic words of brandDictionary's spoken forms
// («Опен Эй Ай» → опен, эй, ай).
var brandWords = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, e := range brandDictionary {
		for _, w := range letterRuns(e.spoken) {
			if isCyrillicWord(w) {
				out[foldWord(w)] = true
			}
		}
	}
	return out
})

// contentWords are the words of text whisper is expected to hear back:
// lowercase, ё→е, Cyrillic only, at least recallMinRunes letters, excluding
// number words, words capitalised mid-sentence (brand transcriptions such as
// «Гитхаб», which whisper writes in Latin) and, with skipBrands, every word
// of a brandDictionary transcription.
func contentWords(text string, skipBrands bool) []string {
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
			if isNumeralWord(w) || (skipBrands && brandWords()[w]) {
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

// hearing is what whisper heard of a take's content words.
type hearing struct {
	words, heard    int  // content words, and how many the transcript has
	tail, tailHeard int  // the same for the last tailWords of them
	lastHeard       bool // the last content word was heard (true when there is none)
	// endsEarly: the last content word was not heard and the transcript ends
	// on one of the tailWords-1 content words before it.
	endsEarly bool
}

// hear matches text's content words against the transcript (on the first
// recallPrefix letters).
func hear(text, transcript string, skipBrands bool) hearing {
	want := contentWords(text, skipBrands)
	got := heardWords(transcript)
	h := hearing{words: len(want), lastHeard: true}
	for i, w := range want {
		p := prefixRunes(w, recallPrefix)
		hit := false
		for _, g := range got {
			if strings.HasPrefix(g, p) {
				hit = true
				break
			}
		}
		inTail := i >= len(want)-tailWords
		if inTail {
			h.tail++
		}
		if hit {
			h.heard++
			if inTail {
				h.tailHeard++
			}
		}
		if i == len(want)-1 {
			h.lastHeard = hit
		}
	}
	// End alignment: whisper's last word is one of the words just before the
	// missing last one, so the take stopped there. A transcript ending on
	// anything else (whisper skipping a word mid-sentence, mishearing the
	// last one) is no evidence of an early stop.
	if n := len(want); n >= tailWords && len(got) > 0 && !h.lastHeard {
		g := got[len(got)-1]
		for _, w := range want[n-tailWords : n-1] {
			if strings.HasPrefix(g, prefixRunes(w, recallPrefix)) {
				h.endsEarly = true
				break
			}
		}
	}
	return h
}

// recall is the share of content words heard. A text with no content words
// — a short interjection — cannot be checked and scores 1.
func (h hearing) recall() float64 {
	if h.words == 0 {
		return 1
	}
	return float64(h.heard) / float64(h.words)
}

func (h hearing) missed() int { return h.words - h.heard }

// tailLost reports that the take lost its end: of the last tailWords content
// words (a text with fewer cannot be checked), fewer than tailMinHeard heard,
// or the last one missing where the transcript ends (endsEarly).
func (h hearing) tailLost() bool {
	return (h.tail >= tailWords && h.tailHeard < tailMinHeard) || h.endsEarly
}

// nearMiss reports a take that passed the tail check without whisper hearing
// all of its end: one of the last tailWords content words, or the last one,
// is missing. Mostly whisper skipping a word, but worth a look in the report.
func (h hearing) nearMiss() bool {
	return !h.tailLost() && (h.tailHeard < h.tail || !h.lastHeard)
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
