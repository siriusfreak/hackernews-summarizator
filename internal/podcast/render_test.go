package podcast

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"hackernews-summarizator/internal/stt"
	"hackernews-summarizator/internal/tts"
)

// renderTake scripts one fake TTS answer.
type renderTake struct {
	kind      string  // "" ok | slow | fast | stall | silent | truncated | runaway | err | apierr | unavailable | cut | cutctx
	rate      float64 // with kind "": speak at this many runes/s instead of 15
	heard     string  // what the fake whisper hears; "" = the input text, "-" = nothing
	hz        float64 // the tone's pitch; 0 = the voice's own (renderVoiceHz)
	lateStart float64
	earlyEnd  float64
}

type renderClip struct {
	text string
	take renderTake
}

// renderFakeTTS synthesizes a square-wave "voice" whose length follows the
// text (15 runes/s) inside 400 ms of digital silence on each side, the shape
// of a real raw chunk, at the voice's pitch. Each call gets its own amplitude
// so the fake whisper can tell which text it is hearing.
type renderFakeTTS struct {
	mu          sync.Mutex
	takes       map[string][]renderTake // per text; the last one repeats; none = ok
	calls       map[string]int
	clips       map[int16]renderClip
	nextAmp     int16
	inflight    int
	maxInflight int
	delay       func(text string) time.Duration
}

func newRenderFakeTTS() *renderFakeTTS {
	return &renderFakeTTS{takes: map[string][]renderTake{}, calls: map[string]int{}, clips: map[int16]renderClip{}, nextAmp: 3000}
}

func (f *renderFakeTTS) SpeakAs(ctx context.Context, text string, voice tts.Voice) (tts.Speech, error) {
	f.mu.Lock()
	f.inflight++
	f.maxInflight = max(f.maxInflight, f.inflight)
	n := f.calls[text]
	f.calls[text]++
	var t renderTake
	if ts := f.takes[text]; len(ts) > 0 {
		t = ts[min(n, len(ts)-1)]
	}
	amp := f.nextAmp
	f.nextAmp++
	f.clips[amp] = renderClip{text: text, take: t}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()

	if f.delay != nil {
		select {
		case <-time.After(f.delay(text)):
		case <-ctx.Done():
			return tts.Speech{}, ctx.Err()
		}
	} else {
		time.Sleep(time.Millisecond) // let other goroutines interleave
	}

	switch t.kind {
	case "err":
		return tts.Speech{}, errors.New("tts: pcm length does not match the token header")
	case "apierr":
		return tts.Speech{}, &tts.APIError{StatusCode: 400, Message: "unknown voice"}
	case "unavailable":
		return tts.Speech{}, fmt.Errorf("tts request: %w: connection refused", tts.ErrUnavailable)
	case "cut": // the Russian server's 500: max_new_tokens ran out
		n := tts.MaxNewTokens(text)
		return tts.Speech{}, &tts.TruncatedError{Generated: n, Budget: n}
	case "cutctx": // the same, the context ran out first
		return tts.Speech{}, &tts.TruncatedError{Generated: 1934, Budget: 4096}
	}

	runes := utf8.RuneCountInString(text)
	speechMs := renderSpeechMs(runes)
	hz := t.hz
	if hz == 0 {
		hz = renderVoiceHz(voice)
	}
	var body []int16
	switch t.kind {
	case "slow": // 8 runes/s: drawn out, yet under the runaway token line
		body = renderTone(amp, round10(runes*1000/8), hz)
	case "fast":
		body = renderTone(amp, round10(runes*1000/30), hz)
	case "stall":
		half := round10(speechMs / 2)
		body = append(append(renderTone(amp, half, hz), make([]int16, 24*2500)...), renderTone(amp, half, hz)...)
	case "silent":
		body = make([]int16, 24*1200)
	default:
		if t.rate > 0 {
			speechMs = round10(int(float64(runes) * 1000 / t.rate))
		}
		body = renderTone(amp, speechMs, hz)
	}
	pcm := append(append(make([]int16, 24*400), body...), make([]int16, 24*400)...)

	sp := tts.Speech{PCM: pcm, OutputTokens: len(pcm)/1920 + 1, MaxNewTokens: tts.MaxNewTokens(text)}
	switch t.kind {
	case "truncated":
		sp.OutputTokens = sp.MaxNewTokens
	case "runaway":
		sp.OutputTokens = int(30+1.8*float64(runes)) + 20
	}
	return sp, nil
}

func (f *renderFakeTTS) callsFor(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[text]
}

// renderFakeSTT "hears" the text the clip was synthesized from, or what the
// take says it hears, with word timestamps spread over the clip.
type renderFakeSTT struct {
	tts         *renderFakeTTS
	fail        func(call int) error
	mu          sync.Mutex
	calls       int
	inflight    int
	maxInflight int
}

func (f *renderFakeSTT) Transcribe(ctx context.Context, pcm []int16, sampleRate int, prompt string) (stt.Transcript, error) {
	f.mu.Lock()
	call := f.calls
	f.calls++
	f.inflight++
	f.maxInflight = max(f.maxInflight, f.inflight)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()
	time.Sleep(time.Millisecond)

	if f.fail != nil {
		if err := f.fail(call); err != nil {
			return stt.Transcript{}, err
		}
	}
	var amp int16
	for _, s := range pcm {
		if s != 0 {
			amp = max(s, -s)
			break
		}
	}
	f.tts.mu.Lock()
	clip, ok := f.tts.clips[amp]
	f.tts.mu.Unlock()
	if !ok {
		return stt.Transcript{}, fmt.Errorf("fake stt: unknown clip amplitude %d", amp)
	}
	text := clip.take.heard
	switch text {
	case "":
		text = clip.text
	case "-":
		text = ""
	}
	fields := strings.Fields(text)
	dur := float64(len(pcm)) / float64(sampleRate)
	start, end := 0.05+clip.take.lateStart, dur-0.1-clip.take.earlyEnd
	var words []stt.Word
	for i, w := range fields {
		step := (end - start) / float64(len(fields))
		words = append(words, stt.Word{Text: w, Start: start + float64(i)*step, End: start + float64(i+1)*step})
	}
	return stt.Transcript{Text: text, Words: words}, nil
}

func renderSpeechMs(runes int) int { return round10(runes * 1000 / 15) }

func round10(ms int) int { return (ms + 5) / 10 * 10 }

// renderTone is a square wave of hz (never zero, so the tone and the
// digital silence around it are told apart sample-exactly).
func renderTone(amp int16, ms int, hz float64) []int16 {
	out := make([]int16, 24*ms)
	for i := range out {
		if _, phase := math.Modf(float64(i) * hz / tts.SampleRate); phase < 0.5 {
			out[i] = amp
		} else {
			out[i] = -amp
		}
	}
	return out
}

// renderVoiceHz is the fake's pitch for a voice: a male one (aiden, the
// cloned ruls-2826) at 140 Hz, any other at 250 Hz, each inside its band of
// the Russian profile.
func renderVoiceHz(v tts.Voice) float64 {
	if v.Name == "aiden" || strings.HasPrefix(v.Name, "ref:") {
		return 140
	}
	return 250
}

// renderRuns returns the lengths (ms) of the non-zero runs of pcm and of the
// zero runs between them, plus the leading and trailing silence.
func renderRuns(pcm []int16) (tones, gaps []int, lead, tail int) {
	i := 0
	for i < len(pcm) && pcm[i] == 0 {
		i++
	}
	lead = i
	for i < len(pcm) {
		j := i
		for j < len(pcm) && pcm[j] != 0 {
			j++
		}
		tones = append(tones, (j-i)/24)
		k := j
		for k < len(pcm) && pcm[k] == 0 {
			k++
		}
		if k == len(pcm) {
			tail = k - j
			break
		}
		gaps = append(gaps, (k-j)/24)
		i = k
	}
	return tones, gaps, lead / 24, tail / 24
}

var renderShow = Show{Name: "Шоу", Hosts: [2]Host{{Name: "Марина", Voice: tts.ServerVoice("vivian")}, {Name: "Олег", Voice: tts.ServerVoice("aiden")}}}

func renderLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const renderSentence = "Сегодня мы разбираем новую версию компилятора и её влияние на скорость сборки проектов."

// renderLine is a distinct one-sentence turn of ~60–90 runes.
func renderLine(i int) string {
	return fmt.Sprintf("Реплика номер %s рассказывает про сборку, тесты и выпуск новой версии%s.",
		strings.Repeat("а", i%7+1), strings.Repeat(" снова", i%5))
}

// speechText is what the renderer sends to TTS for a one-chunk turn.
func speechText(turn string) string {
	chunks := Chunks(ForSpeech(turn), ChunkMaxRunes)
	if len(chunks) != 1 {
		panic(fmt.Sprintf("turn %q makes %d chunks", turn, len(chunks)))
	}
	return chunks[0]
}

func oneTurn(text string) Script {
	return Script{Segments: []Segment{{Turns: []Turn{{Host: 0, Text: text}}}}}
}

// manyTurns is one segment of n distinct turns, alternating hosts.
func manyTurns(n int) (Script, []string) {
	var turns []Turn
	var texts []string
	for i := range n {
		t := renderLine(i) + strings.Repeat(" Да.", i/7) // keep every text distinct
		texts = append(texts, speechText(t))
		turns = append(turns, Turn{Host: i % 2, Text: t})
	}
	return Script{Segments: []Segment{{Turns: turns}}}, texts
}

func TestRenderRejectsBadTakesAndRetries(t *testing.T) {
	cases := []struct {
		name   string
		take   renderTake
		reason string
		qa     QAProfile // zero = the default, the Russian model's
	}{
		// At the token limit a take is always also over the runaway line.
		{name: "truncated", take: renderTake{kind: "truncated"}, reason: reasonTruncated},
		{name: "runaway", take: renderTake{kind: "runaway"}, reason: reasonRunaway},
		{name: "no speech", take: renderTake{kind: "silent"}, reason: reasonNoSpeech},
		// 8 runes/s stays under the German model's runaway line; the Russian
		// one's is tighter (0.85–1.30 tokens per rune measured), so the same
		// take is a runaway there.
		{name: "drawn out", take: renderTake{kind: "slow"}, reason: reasonSlow, qa: qaGerman},
		{name: "drawn out is a runaway on the Russian model", take: renderTake{kind: "slow"}, reason: reasonRunaway},
		{name: "too fast", take: renderTake{kind: "fast"}, reason: reasonFast},
		{name: "stall", take: renderTake{kind: "stall"}, reason: reasonStall},
		{name: "not heard", take: renderTake{heard: "совсем другие слова здесь"}, reason: reasonRecall, qa: qaGerman},
		// 7 of 9 content words heard is enough recall, but the last two are
		// missing: the model stopped early.
		{name: "lost its end", take: renderTake{heard: "Сегодня мы разбираем новую версию компилятора и её влияние на скорость"}, reason: reasonTail},
		{name: "hum before speech", take: renderTake{lateStart: 1.5}, reason: reasonLateStart},
		{name: "moan after speech", take: renderTake{earlyEnd: 2.0}, reason: reasonEarlyEnd},
		{name: "malformed answer", take: renderTake{kind: "err"}, reason: reasonError},
		// The Russian server's out-of-tokens 500 at max_new_tokens: another
		// take may end in time.
		{name: "cut off at max_new_tokens", take: renderTake{kind: "cut"}, reason: reasonTruncated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRenderFakeTTS()
			fake.takes[speechText(renderSentence)] = []renderTake{tc.take, {}}
			opts := []RendererOption{WithTranscriber(&renderFakeSTT{tts: fake})}
			if tc.qa.name != "" {
				opts = append(opts, WithQAProfile(tc.qa))
			}
			r := NewRenderer(fake, renderShow, renderLogger(), opts...)

			pcm, rate, st, err := r.RenderWithStats(context.Background(), oneTurn(renderSentence))
			if err != nil {
				t.Fatal(err)
			}
			if rate != tts.SampleRate || len(pcm) == 0 {
				t.Fatalf("rate %d, %d samples", rate, len(pcm))
			}
			if st.Requests != 2 || st.Retries != 1 || st.Rejected[tc.reason] != 1 {
				t.Errorf("requests %d, retries %d, rejected %v; want 2, 1, {%s:1}", st.Requests, st.Retries, st.Rejected, tc.reason)
			}
			if want := 1 + btoi(tc.take.kind == "truncated"); len(st.Rejected) != want {
				t.Errorf("rejected %v: a take should fail only the %s check", st.Rejected, tc.reason)
			}
			if st.DroppedChunks != 0 || st.LeastBad != 0 || st.Resplit != 0 {
				t.Errorf("unexpected fallback: %+v", st)
			}
			// The kept take is the good one: its tone has the normal length.
			tones, _, _, _ := renderRuns(pcm)
			if want := renderSpeechMs(utf8.RuneCountInString(renderSentence)); len(tones) != 1 || tones[0] != want {
				t.Errorf("tones %v, want [%d]", tones, want)
			}
		})
	}
}

func TestRenderGoodTakeNeedsOneRequest(t *testing.T) {
	fake := newRenderFakeTTS()
	ear := &renderFakeSTT{tts: fake}
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear))
	_, _, st, err := r.RenderWithStats(context.Background(), oneTurn(renderSentence))
	if err != nil {
		t.Fatal(err)
	}
	if st.Requests != 1 || st.Retries != 0 || st.Transcribed != 1 || ear.calls != 1 {
		t.Errorf("stats %+v, whisper calls %d", st, ear.calls)
	}
}

// resplitTurn is a one-chunk turn of three sentences, each at least
// chunkMinRunes long, so a re-split renders them one by one.
const resplitTurn = "Первое предложение про компилятор и сборку. Второе предложение про тесты и скорость. Третье предложение про релиз и дальнейшие планы."

func TestRenderResplitsAChunkThatKeepsFailing(t *testing.T) {
	text := speechText(resplitTurn)
	sents := Sentences(text)
	if len(sents) != 3 {
		t.Fatalf("sentences %q", sents)
	}
	for _, s := range sents {
		if n := utf8.RuneCountInString(s); n < chunkMinRunes {
			t.Fatalf("sentence %q has %d runes; the test needs every one to stand alone", s, n)
		}
	}
	fake := newRenderFakeTTS()
	fake.takes[text] = []renderTake{{heard: "-"}}
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))

	pcm, _, st, err := r.RenderWithStats(context.Background(), oneTurn(resplitTurn))
	if err != nil {
		t.Fatal(err)
	}
	if got := fake.callsFor(text); got != chunkAttempts {
		t.Errorf("whole chunk tried %d times, want %d", got, chunkAttempts)
	}
	for _, s := range sents {
		if got := fake.callsFor(s); got != 1 {
			t.Errorf("sentence %q tried %d times, want 1", s, got)
		}
	}
	if st.Resplit != 1 || st.DroppedChunks != 0 || st.Requests != chunkAttempts+3 || st.Rejected[reasonRecall] != chunkAttempts {
		t.Errorf("stats %+v", st)
	}
	tones, gaps, _, _ := renderRuns(pcm)
	var want []int
	for _, s := range sents {
		want = append(want, renderSpeechMs(utf8.RuneCountInString(s)))
	}
	if fmt.Sprint(tones) != fmt.Sprint(want) {
		t.Errorf("tones %v, want %v (sentences in order)", tones, want)
	}
	if fmt.Sprint(gaps) != fmt.Sprint([]int{gapSameMs, gapSameMs}) {
		t.Errorf("gaps %v, want the same-speaker pause between sentences", gaps)
	}
}

func TestRenderResplitKeepsShortSentencesWithANeighbour(t *testing.T) {
	long1 := "Первое длинное предложение про компилятор, сборку и тесты в большом проекте."
	long2 := "Второе длинное предложение про релиз, дальнейшие планы и скорость работы."
	cases := []struct {
		name   string
		turn   string
		pieces []string // what the re-split sends to TTS, in order
	}{
		{
			// «Да.» alone is what the model drawls, and too short for the
			// slow and recall checks to notice.
			name:   "a short sentence goes out with the next one",
			turn:   "Да. " + long1 + " " + long2,
			pieces: []string{"Да. " + long1, long2},
		},
		{
			// Merging would leave one piece, i.e. no re-split at all: the
			// long sentence keeps its own fresh attempts instead.
			name:   "a chunk that would collapse into one piece keeps its sentences",
			turn:   "Да. " + long1,
			pieces: []string{"Да.", long1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := speechText(tc.turn)
			if Sentences(text)[0] != "Да." {
				t.Fatalf("sentences %q", Sentences(text))
			}
			fake := newRenderFakeTTS()
			fake.takes[text] = []renderTake{{heard: "-"}}
			r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))

			pcm, _, st, err := r.RenderWithStats(context.Background(), oneTurn(tc.turn))
			if err != nil {
				t.Fatal(err)
			}
			if st.Resplit != 1 || st.Requests != chunkAttempts+len(tc.pieces) || st.DroppedChunks != 0 {
				t.Errorf("stats %+v", st)
			}
			var want []int
			for _, p := range tc.pieces {
				if got := fake.callsFor(p); got != 1 {
					t.Errorf("piece %q sent %d times, want 1", p, got)
				}
				want = append(want, renderSpeechMs(utf8.RuneCountInString(p)))
			}
			if !slices.Contains(tc.pieces, "Да.") && fake.callsFor("Да.") != 0 {
				t.Error("«Да.» was sent to TTS on its own")
			}
			if tones, _, _, _ := renderRuns(pcm); fmt.Sprint(tones) != fmt.Sprint(want) {
				t.Errorf("tones %v, want %v", tones, want)
			}
		})
	}
}

func TestRenderResplitFallsBackToTheWholeTake(t *testing.T) {
	text := speechText(resplitTurn)
	sents := Sentences(text)
	wholeMs := renderSpeechMs(utf8.RuneCountInString(text))
	cases := []struct {
		name  string
		takes map[string][]renderTake
		qa    bool
		// want: the whole take (one tone of wholeMs), or the pieces kept
		// with the middle sentence dropped.
		whole    bool
		wholeMs  int
		leastBad int
	}{
		{
			name: "a complete take rejected for a hum beats losing a sentence",
			takes: map[string][]renderTake{
				text:     {{lateStart: 1.5}},
				sents[0]: {{kind: "slow"}}, // kept as least-bad, then not needed
				sents[1]: {{kind: "runaway"}},
			},
			qa: true, whole: true, wholeMs: wholeMs, leastBad: 1,
		},
		{
			name: "without QA any complete whole take beats losing a sentence",
			takes: map[string][]renderTake{
				text:     {{kind: "fast"}},
				sents[1]: {{kind: "runaway"}},
			},
			whole: true, wholeMs: round10(utf8.RuneCountInString(text) * 1000 / 30), leastBad: 1,
		},
		{
			// Its recall (7 of 10 content words) is no worse than the share
			// of the text the pieces saved (90 of 129 runes), but its last
			// sentence is missing: keeping it would lose that sentence
			// without a trace in the stats.
			name: "a whole take that lost its end is not kept",
			takes: map[string][]renderTake{
				text:     {{heard: "Первое предложение про компилятор и сборку. Второе предложение про тесты и скорость. Третье предложение про"}},
				sents[1]: {{kind: "runaway"}},
			},
			qa: true,
		},
		{
			// Half the content words heard is acceptable on its own, but the
			// pieces saved two thirds of the text.
			name: "a whole take heard less than the pieces saved is not kept",
			takes: map[string][]renderTake{
				text:     {{heard: "предложение компилятор сборку"}},
				sents[1]: {{kind: "runaway"}},
			},
			qa: true,
		},
		{
			name: "an unusable whole take is not kept",
			takes: map[string][]renderTake{
				text:     {{kind: "runaway"}},
				sents[1]: {{kind: "runaway"}},
			},
			qa: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRenderFakeTTS()
			fake.takes = tc.takes
			var opts []RendererOption
			if tc.qa {
				opts = append(opts, WithTranscriber(&renderFakeSTT{tts: fake}))
			}
			// 24 good turns around it keep a single drop inside the budget.
			script, _ := manyTurns(24)
			script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: 0, Text: resplitTurn})
			r := NewRenderer(fake, renderShow, renderLogger(), opts...)

			pcm, _, st, err := r.RenderWithStats(context.Background(), script)
			if err != nil {
				t.Fatal(err)
			}
			if got := fake.callsFor(sents[1]); st.Resplit != 1 || got != sentenceAttempts {
				t.Errorf("resplit %d, the lost sentence tried %d times", st.Resplit, got)
			}
			tones, _, _, _ := renderRuns(pcm)
			tones = tones[24:]
			if tc.whole {
				if fmt.Sprint(tones) != fmt.Sprint([]int{tc.wholeMs}) {
					t.Errorf("tones %v, want the whole take [%d]", tones, tc.wholeMs)
				}
				if st.LeastBad != tc.leastBad || st.DroppedChunks != 0 || st.DroppedPieces != 0 || st.DroppedRunes != 0 {
					t.Errorf("least-bad %d, dropped chunks %d pieces %d runes %d; want %d, 0, 0, 0",
						st.LeastBad, st.DroppedChunks, st.DroppedPieces, st.DroppedRunes, tc.leastBad)
				}
				return
			}
			want := []int{renderSpeechMs(utf8.RuneCountInString(sents[0])), renderSpeechMs(utf8.RuneCountInString(sents[2]))}
			if fmt.Sprint(tones) != fmt.Sprint(want) {
				t.Errorf("tones %v, want the first and last sentences %v", tones, want)
			}
			if st.LeastBad != 0 || st.DroppedChunks != 1 || st.DroppedPieces != 1 || st.DroppedRunes != utf8.RuneCountInString(sents[1]) {
				t.Errorf("least-bad %d, dropped chunks %d pieces %d runes %d", st.LeastBad, st.DroppedChunks, st.DroppedPieces, st.DroppedRunes)
			}
		})
	}
}

func TestRenderResplitSentencesGetTwoAttemptsAndMayDrop(t *testing.T) {
	turn := "Первое предложение про компилятор и сборку. Второе предложение про тесты и скорость."
	text := speechText(turn)
	sents := Sentences(text)
	fake := newRenderFakeTTS()
	fake.takes[text] = []renderTake{{heard: "-"}}
	fake.takes[sents[1]] = []renderTake{{heard: "-"}}
	script, _ := manyTurns(24)
	script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: 1, Text: turn})
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))

	_, _, st, err := r.RenderWithStats(context.Background(), script)
	if err != nil {
		t.Fatal(err)
	}
	if got := fake.callsFor(sents[1]); got != sentenceAttempts {
		t.Errorf("failing sentence tried %d times, want %d", got, sentenceAttempts)
	}
	if st.DroppedChunks != 1 || st.DroppedPieces != 1 || st.DroppedRunes != utf8.RuneCountInString(sents[1]) {
		t.Errorf("drops: chunks %d pieces %d runes %d", st.DroppedChunks, st.DroppedPieces, st.DroppedRunes)
	}
}

func TestRenderLeastBadTake(t *testing.T) {
	cases := []struct {
		name     string
		takes    []renderTake
		qa       bool
		leastBad int
		dropped  int
		speechMs int // expected kept tone(s) total; 0 = dropped
		tones    int // expected kept tones (a stalled take has two); 0 = not checked
	}{
		{
			name:  "intelligible takes: the shortest failing one is kept",
			takes: []renderTake{{kind: "slow"}, {kind: "stall"}, {kind: "slow"}},
			qa:    true, leastBad: 1,
			speechMs: 2 * round10(renderSpeechMs(utf8.RuneCountInString(speechText(renderSentence)))/2),
		},
		{
			name:  "better recall wins over length",
			takes: []renderTake{{heard: "сегодня мы разбираем новую версию компилятора и её влияние"}, {kind: "stall"}, {heard: "сегодня мы"}},
			qa:    true, leastBad: 1,
			speechMs: 2 * round10(renderSpeechMs(utf8.RuneCountInString(speechText(renderSentence)))/2),
		},
		{
			// The first take was heard better (7 of 9 content words against
			// 5), but its end is missing.
			name: "a take that kept its end wins over better recall",
			takes: []renderTake{
				{heard: "Сегодня мы разбираем новую версию компилятора и её влияние на скорость"},
				{kind: "stall", heard: "сегодня разбираем скорость сборки проектов"},
				{heard: "сегодня мы"},
			},
			qa: true, leastBad: 1, tones: 2,
			speechMs: 2 * round10(renderSpeechMs(utf8.RuneCountInString(speechText(renderSentence)))/2),
		},
		{
			name:  "unintelligible takes are dropped",
			takes: []renderTake{{heard: "-"}},
			qa:    true, dropped: 1,
		},
		{
			name:  "recall at 0.5 is enough as a last resort",
			takes: []renderTake{{heard: "сегодня разбираем новую версию компилятора"}},
			qa:    true, leastBad: 1,
			speechMs: renderSpeechMs(utf8.RuneCountInString(speechText(renderSentence))),
		},
		{
			name:     "without QA a complete take is kept",
			takes:    []renderTake{{kind: "truncated"}, {kind: "runaway"}, {kind: "stall"}},
			leastBad: 1,
			speechMs: 2 * round10(renderSpeechMs(utf8.RuneCountInString(speechText(renderSentence)))/2),
		},
		{
			name:    "without QA truncated and runaway takes are never kept",
			takes:   []renderTake{{kind: "truncated"}, {kind: "runaway"}, {kind: "silent"}},
			dropped: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRenderFakeTTS()
			fake.takes[speechText(renderSentence)] = tc.takes
			var opts []RendererOption
			if tc.qa {
				opts = append(opts, WithTranscriber(&renderFakeSTT{tts: fake}))
			}
			// 24 good turns around it keep a single drop inside the budget.
			script, _ := manyTurns(24)
			script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: 0, Text: renderSentence})
			r := NewRenderer(fake, renderShow, renderLogger(), opts...)

			pcm, _, st, err := r.RenderWithStats(context.Background(), script)
			if err != nil {
				t.Fatal(err)
			}
			if got := fake.callsFor(speechText(renderSentence)); got != chunkAttempts {
				t.Errorf("tried %d times, want %d", got, chunkAttempts)
			}
			if st.LeastBad != tc.leastBad || st.DroppedChunks != tc.dropped || st.Resplit != 0 {
				t.Errorf("least-bad %d dropped %d resplit %d, want %d %d 0", st.LeastBad, st.DroppedChunks, st.Resplit, tc.leastBad, tc.dropped)
			}
			tones, _, _, _ := renderRuns(pcm)
			lastTurns := 24
			if tc.speechMs == 0 {
				if len(tones) != lastTurns {
					t.Errorf("%d tones, want %d (the bad sentence dropped)", len(tones), lastTurns)
				}
				return
			}
			kept := 0
			for _, n := range tones[lastTurns:] {
				kept += n
			}
			if kept != tc.speechMs {
				t.Errorf("kept %d ms of speech, want %d (tones %v)", kept, tc.speechMs, tones[lastTurns:])
			}
			if tc.tones > 0 && len(tones)-lastTurns != tc.tones {
				t.Errorf("kept tones %v, want %d", tones[lastTurns:], tc.tones)
			}
		})
	}
}

func TestRenderDropBudget(t *testing.T) {
	for _, bad := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d of 25 dropped", bad), func(t *testing.T) {
			script, texts := manyTurns(25)
			fake := newRenderFakeTTS()
			for _, txt := range texts[:bad] {
				fake.takes[txt] = []renderTake{{heard: "-"}}
			}
			r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))
			pcm, _, st, err := r.RenderWithStats(context.Background(), script)
			if bad == 1 {
				if err != nil {
					t.Fatalf("4%% dropped should pass: %v", err)
				}
				if st.DroppedChunks != 1 || len(pcm) == 0 {
					t.Errorf("dropped %d", st.DroppedChunks)
				}
				return
			}
			if !errors.Is(err, errTooManyDrops) || !strings.Contains(err.Error(), "2 of 25 chunks") {
				t.Fatalf("8%% dropped should fail with the counts, got %v", err)
			}
			if pcm != nil {
				t.Error("a failed render returned audio")
			}
		})
	}
}

func TestRenderFailsFastWhenTTSIsUnavailable(t *testing.T) {
	script, texts := manyTurns(30)
	fake := newRenderFakeTTS()
	fake.takes[texts[2]] = []renderTake{{kind: "unavailable"}}
	fake.delay = func(text string) time.Duration { return 20 * time.Millisecond }
	r := NewRenderer(fake, renderShow, renderLogger())

	_, _, st, err := r.RenderWithStats(context.Background(), script)
	if !errors.Is(err, tts.ErrUnavailable) {
		t.Fatalf("err = %v, want tts.ErrUnavailable", err)
	}
	if fake.callsFor(texts[2]) != 1 {
		t.Errorf("an unavailable service was retried by the renderer %d times", fake.callsFor(texts[2]))
	}
	if st.Requests >= 30 {
		t.Errorf("%d requests: the render did not stop early", st.Requests)
	}
}

func TestRenderClientErrorIsNotRetriedVerbatim(t *testing.T) {
	script, _ := manyTurns(24)
	script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: 0, Text: renderSentence})
	fake := newRenderFakeTTS()
	text := speechText(renderSentence)
	fake.takes[text] = []renderTake{{kind: "apierr"}}
	r := NewRenderer(fake, renderShow, renderLogger())

	_, _, st, err := r.RenderWithStats(context.Background(), script)
	if err != nil {
		t.Fatal(err)
	}
	if fake.callsFor(text) != 1 || st.DroppedChunks != 1 || st.Rejected[reasonError] != 1 {
		t.Errorf("calls %d, stats %+v", fake.callsFor(text), st)
	}
}

func TestRenderWhisperFailuresOnlySkipQA(t *testing.T) {
	t.Run("errors skip the check", func(t *testing.T) {
		script, _ := manyTurns(6)
		fake := newRenderFakeTTS()
		ear := &renderFakeSTT{tts: fake, fail: func(int) error { return errors.New("stt returned 422: bad file") }}
		r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear))
		_, _, st, err := r.RenderWithStats(context.Background(), script)
		if err != nil {
			t.Fatal(err)
		}
		if st.WhisperSkipped != 6 || st.Transcribed != 0 || st.WhisperOff || st.Requests != 6 {
			t.Errorf("stats %+v", st)
		}
	})
	t.Run("an outage switches QA off", func(t *testing.T) {
		script, _ := manyTurns(20)
		fake := newRenderFakeTTS()
		ear := &renderFakeSTT{tts: fake, fail: func(int) error { return fmt.Errorf("%w: connection refused", stt.ErrUnavailable) }}
		r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear))
		_, _, st, err := r.RenderWithStats(context.Background(), script)
		if err != nil {
			t.Fatal(err)
		}
		if !st.WhisperOff || st.WhisperSkipped != 20 || st.Transcribed != 0 {
			t.Errorf("stats %+v", st)
		}
		if ear.calls > earDownAfter+defaultSTTSlots-1 {
			t.Errorf("whisper called %d times after it was switched off", ear.calls)
		}
	})
}

func TestRenderKeepsOrderAndPauses(t *testing.T) {
	var long []string
	for i := range 6 {
		long = append(long, fmt.Sprintf("Это длинное предложение номер %s о сборке, тестах и выпуске версии.", strings.Repeat("я", i+1)))
	}
	script := Script{Segments: []Segment{
		{Turns: []Turn{
			{Host: 0, Text: strings.Join(long, " ")}, // two chunks of one turn
			{Host: 1, Text: "Олег отвечает коротко, но по делу и без лишних слов."},
		}},
		{Turns: []Turn{
			{Host: 1, Text: "Новая тема начинается с того же ведущего, что закончил прошлую."},
			{Host: 1, Text: "И он же продолжает следующей репликой, чуть длиннее первой, для проверки."},
			{Host: 0, Text: "Марина завершает."},
		}},
	}}

	var texts []string
	var hosts, segs []int
	for si, seg := range script.Segments {
		for _, turn := range seg.Turns {
			for _, c := range Chunks(ForSpeech(turn.Text), ChunkMaxRunes) {
				texts = append(texts, c)
				hosts = append(hosts, turn.Host)
				segs = append(segs, si)
			}
		}
	}
	if len(texts) != 6 {
		t.Fatalf("plan has %d chunks, want 6: %q", len(texts), texts)
	}

	fake := newRenderFakeTTS()
	// Later chunks finish first: order must come from the script, not from
	// completion.
	fake.delay = func(text string) time.Duration {
		for i, t := range texts {
			if t == text {
				return time.Duration(len(texts)-i) * 15 * time.Millisecond
			}
		}
		return 0
	}
	ear := &renderFakeSTT{tts: fake}
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear))
	pcm, _, st, err := r.RenderWithStats(context.Background(), script)
	if err != nil {
		t.Fatal(err)
	}

	tones, gaps, lead, tail := renderRuns(pcm)
	var wantTones []int
	for _, txt := range texts {
		wantTones = append(wantTones, renderSpeechMs(utf8.RuneCountInString(txt)))
	}
	if fmt.Sprint(tones) != fmt.Sprint(wantTones) {
		t.Fatalf("tones %v, want %v", tones, wantTones)
	}
	wantGaps := []int{gapSameMs, gapChangeMs, gapSectionMs, gapSameMs, gapChangeMs}
	if fmt.Sprint(gaps) != fmt.Sprint(wantGaps) {
		t.Errorf("gaps %v ms, want %v", gaps, wantGaps)
	}
	if lead != leadInMs+40 || tail != 100+tailOutMs {
		t.Errorf("lead %d ms, tail %d ms", lead, tail)
	}
	if st.Chunks != 6 || st.Turns != 5 {
		t.Errorf("chunks %d turns %d", st.Chunks, st.Turns)
	}
	sum := 0
	for _, n := range wantTones {
		sum += n + 140
	}
	if got := int(st.Speech / time.Millisecond); got != sum {
		t.Errorf("speech %d ms, want %d", got, sum)
	}
	if st.Duration != time.Duration(len(pcm))*time.Second/tts.SampleRate {
		t.Errorf("duration %v for %d samples", st.Duration, len(pcm))
	}
	// Voices are levelled: every trimmed chunk (tone plus its 140 ms of kept
	// margin) is brought to -22 dBFS RMS, so the tone alone sits slightly
	// above it.
	for i, level := range renderToneLevels(pcm) {
		want := -22 + 10*math.Log10(float64(wantTones[i]+140)/float64(wantTones[i]))
		if math.Abs(level-want) > 0.05 {
			t.Errorf("tone %d at %.2f dBFS, want %.2f", i, level, want)
		}
	}
}

func renderToneLevels(pcm []int16) []float64 {
	var out []float64
	for i := 0; i < len(pcm); {
		if pcm[i] == 0 {
			i++
			continue
		}
		j := i
		var sum float64
		for j < len(pcm) && pcm[j] != 0 {
			sum += float64(pcm[j]) * float64(pcm[j])
			j++
		}
		out = append(out, 20*math.Log10(math.Sqrt(sum/float64(j-i))/32768))
		i = j
	}
	return out
}

func TestRenderRespectsConcurrencyLimits(t *testing.T) {
	script, _ := manyTurns(24)
	fake := newRenderFakeTTS()
	fake.delay = func(string) time.Duration { return 15 * time.Millisecond }
	ear := &renderFakeSTT{tts: fake}
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear))
	if _, _, _, err := r.RenderWithStats(context.Background(), script); err != nil {
		t.Fatal(err)
	}
	if fake.maxInflight != defaultTTSSlots {
		t.Errorf("max concurrent TTS requests %d, want %d", fake.maxInflight, defaultTTSSlots)
	}
	if ear.maxInflight < 1 || ear.maxInflight > defaultSTTSlots {
		t.Errorf("max concurrent whisper requests %d, want 1..%d", ear.maxInflight, defaultSTTSlots)
	}
}

func TestRenderPlanErrors(t *testing.T) {
	r := NewRenderer(newRenderFakeTTS(), renderShow, renderLogger())
	if _, _, err := r.Render(context.Background(), Script{}); err == nil {
		t.Error("empty script rendered")
	}
	nothing := Script{Segments: []Segment{{Turns: []Turn{{Host: 0, Text: "(смеётся)"}, {Host: 1, Text: "..."}, {Host: 0, Text: "```\n---\n```"}}}}}
	fake := newRenderFakeTTS()
	if _, _, err := NewRenderer(fake, renderShow, renderLogger()).Render(context.Background(), nothing); err == nil {
		t.Error("a script with nothing to say rendered")
	}
	if len(fake.calls) != 0 {
		t.Errorf("sent %v to TTS", fake.calls)
	}
	noVoice := NewRenderer(newRenderFakeTTS(), Show{}, renderLogger())
	if _, _, err := noVoice.Render(context.Background(), oneTurn(renderSentence)); err == nil {
		t.Error("rendered without a voice")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := r.Render(ctx, oneTurn(renderSentence)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled render: %v", err)
	}
}

// voicedTTS is a Speaker with the TTS client's voices list.
type voicedTTS struct {
	*renderFakeTTS
	voices []string
	err    error
	calls  int
}

func (v *voicedTTS) Voices(ctx context.Context) ([]string, error) {
	v.calls++
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("tts voices: %w", err)
	}
	return v.voices, v.err
}

func TestRendererPreflight(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name    string
		sp      Speaker
		ctx     context.Context
		is      error  // the error must wrap this
		errText string // or contain this; neither = no error
	}{
		{name: "both voices offered", sp: &voicedTTS{voices: []string{"aiden", "default", "vivian"}}},
		{name: "names match in any case", sp: &voicedTTS{voices: []string{"Aiden", "VIVIAN"}}},
		{
			name: "service down",
			sp:   &voicedTTS{err: fmt.Errorf("tts voices: %w: connection refused", tts.ErrUnavailable)},
			is:   tts.ErrUnavailable,
		},
		{name: "a voice is missing", sp: &voicedTTS{voices: []string{"aiden", "ryan"}}, errText: `voice "vivian" of host Марина`},
		{
			name: "an endpoint quirk does not block the episode",
			sp:   &voicedTTS{err: fmt.Errorf("tts voices: %w", &tts.APIError{StatusCode: 404, Message: "Not Found"})},
		},
		{name: "an odd body does not block the episode", sp: &voicedTTS{err: errors.New("tts voices: decode: unexpected EOF")}},
		{name: "an empty list is not checked", sp: &voicedTTS{voices: []string{}}},
		{name: "a speaker without a voices list", sp: newRenderFakeTTS()},
		{name: "cancelled", sp: &voicedTTS{voices: []string{"aiden", "vivian"}}, ctx: cancelled, is: context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			err := NewRenderer(tc.sp, renderShow, renderLogger()).Preflight(ctx)
			switch {
			case tc.is != nil:
				if !errors.Is(err, tc.is) {
					t.Errorf("err = %v, want %v", err, tc.is)
				}
			case tc.errText != "":
				if err == nil || !strings.Contains(err.Error(), tc.errText) {
					t.Errorf("err = %v, want one naming %s", err, tc.errText)
				}
			case err != nil:
				t.Errorf("err = %v, want none", err)
			}
		})
	}
}

func TestContentRecall(t *testing.T) {
	cases := []struct {
		name       string
		text, said string
		want       float64
	}{
		{"all heard", "Сегодня разбираем новую версию компилятора.", "Сегодня разбираем новую версию компилятора.", 1},
		{"case endings differ", "Разбираем компилятор.", "разбирали компилятора", 1},
		{"five-letter words match whole", "Разбираем новую версию.", "разбирали новые версии", 2.0 / 3},
		{"nothing heard", "Разбираем новую версию.", "", 0},
		{"half heard", "Разбираем новую версию компилятора.", "разбираем новую", 0.5},
		{"ё folds to е", "Ещё вчера всё работало.", "еще вчера все работало", 1},
		{"short words do not count", "Да, это так и был.", "", 1},
		{"number words are skipped", "Двадцать пять процентов пользователей ушли.", "25% пользователей ушли", 1},
		{"brands capitalised mid-sentence are skipped", "Мы открыли Гитхаб и Кубернетис вчера.", "Мы открыли GitHub и Kubernetes вчера", 1},
		{"capital at sentence start counts", "Гитхаб упал. Кубернетис тоже.", "GitHub упал. Kubernetes тоже.", 0.5},
		{"a dash does not start a sentence", "Вчера — Гитхаб упал.", "вчера упал", 1},
		{"latin words are skipped", "Модель GPT работает быстро.", "модель работает быстро", 1},
		{"prefix of five letters", "Компилятор ускорился.", "компилятору ускорение", 1},
		{"four-letter words match whole", "Этот тест прошёл.", "этот тост прошел", 2.0 / 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hear(tc.text, tc.said, false).recall(); math.Abs(got-tc.want) > 1e-9 {
				t.Errorf("recall = %.3f, want %.3f (words %q)", got, tc.want, contentWords(tc.text, false))
			}
		})
	}
}
