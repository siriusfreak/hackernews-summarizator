package podcast

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/tts"
)

func TestQAProfileFor(t *testing.T) {
	for _, name := range []string{ProfileRussian, ProfileGerman} {
		p, err := QAProfileFor(name)
		if err != nil || p.Name() != name {
			t.Errorf("QAProfileFor(%q) = %q, %v", name, p.Name(), err)
		}
	}
	if _, err := QAProfileFor("fr"); err == nil || !strings.Contains(err.Error(), `"ru"`) {
		t.Errorf("unknown profile: err = %v, want one naming the valid ones", err)
	}
	if got := NewRenderer(newRenderFakeTTS(), renderShow, renderLogger()).qa.Name(); got != ProfileRussian {
		t.Errorf("default profile %q, want the production model's (%q)", got, ProfileRussian)
	}
	if got := NewRenderer(newRenderFakeTTS(), renderShow, renderLogger(), WithQAProfile(qaGerman)).qa.Name(); got != ProfileGerman {
		t.Errorf("WithQAProfile: profile %q", got)
	}
}

// The values each profile was measured with (see qaRussian, qaGerman).
func TestQAProfileValues(t *testing.T) {
	cases := []struct {
		p             QAProfile
		maxRate       float64
		tokens, runes int
		runaway       bool
	}{
		// Russian: 25 + 1.3·runes.
		{qaRussian, 21, 155, 100, false},
		{qaRussian, 21, 156, 100, true},
		// «Да.» measured at ≤ 19 tokens; the bound is 28.9.
		{qaRussian, 21, 28, 3, false},
		{qaRussian, 21, 29, 3, true},
		// German: 30 + 1.8·runes.
		{qaGerman, 22, 210, 100, false},
		{qaGerman, 22, 211, 100, true},
		{qaGerman, 22, 55, 4, true}, // a drawled interjection
	}
	for _, tc := range cases {
		if tc.p.maxRunesPerSec != tc.maxRate {
			t.Errorf("%s: max rate %v, want %v", tc.p.Name(), tc.p.maxRunesPerSec, tc.maxRate)
		}
		if got := tc.p.runaway(tc.tokens, tc.runes); got != tc.runaway {
			t.Errorf("%s: runaway(%d tokens, %d runes) = %v, want %v", tc.p.Name(), tc.tokens, tc.runes, got, tc.runaway)
		}
	}
	// Any take at the generation limit is far past either runaway bound, so
	// a 200 at max_new_tokens is rejected whatever its Truncated() says.
	for _, p := range []QAProfile{qaRussian, qaGerman} {
		for _, runes := range []int{1, 3, 40, 600, 950} {
			if limit := tts.MaxNewTokens(strings.Repeat("я", runes)); !p.runaway(limit, runes) {
				t.Errorf("%s: %d tokens for %d runes is not a runaway", p.Name(), limit, runes)
			}
		}
	}
}

func TestHearSkipsBrandWords(t *testing.T) {
	// Whisper writes the brand at the start of a sentence in Latin: with the
	// German profile's rules it is a miss.
	text, said := "Клод выпустил модель.", "Claude выпустил модель."
	if got := hear(text, said, false); got.recall() >= minRecall {
		t.Errorf("without brand skipping: recall %.2f (words %q)", got.recall(), contentWords(text, false))
	}
	if got := hear(text, said, true); got.recall() != 1 || got.words != 2 {
		t.Errorf("with brand skipping: %+v, want 2 words, all heard (words %q)", got, contentWords(text, true))
	}
	// Every word of a multi-word transcription, in any case and place.
	if w := contentWords("Опен Эй Ай и Хакер Ньюс обсуждают; потом хакер ньюс снова.", true); strings.Join(w, " ") != "обсуждают потом снова" {
		t.Errorf("content words %q", w)
	}
	// Words that only contain a brand are kept.
	if w := contentWords("Метаданные и кодексы.", true); strings.Join(w, " ") != "метаданные кодексы" {
		t.Errorf("content words %q", w)
	}
}

func TestHearTail(t *testing.T) {
	const text = "Сегодня разбираем новую версию компилятора и скорость сборки проектов."
	cases := []struct {
		name, said     string
		lost, nearMiss bool
	}{
		{"all heard", "Сегодня разбираем новую версию компилятора и скорость сборки проектов.", false, false},
		{"one of the last three missed", "Сегодня разбираем новую версию компилятора и скорость проектов.", false, true},
		{"stopped early", "Сегодня разбираем новую версию компилятора и скорость", true, false},
		// One miss and 2 of the last 3 heard, but the transcript ends on the
		// word before the missing last one: the model stopped there.
		{"stopped one word short", "Сегодня разбираем новую версию компилятора и скорость сборки.", true, false},
		{"stopped one word short, other case ending", "Сегодня разбираем новую версию компилятора и скорость сборкой", true, false},
		{"stopped two words short", "Сегодня разбираем новую версию компилятора и скорость.", true, false},
		// The last word misheard past the prefix match: whisper's last word
		// is not one of the words before it, so nothing says the take
		// stopped early.
		{"last word misheard", "Сегодня разбираем новую версию компилятора и скорость сборки прожектов.", false, true},
		// Whisper adds a word after the end it did hear.
		{"last word missed, something else after it", "Сегодня разбираем новую версию компилятора и скорость сборки, да.", false, true},
		{"the end only", "скорость сборки проектов", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := hear(text, tc.said, true)
			if h.tailLost() != tc.lost || h.nearMiss() != tc.nearMiss {
				t.Errorf("tailLost = %v, nearMiss = %v; want %v, %v (%+v)", h.tailLost(), h.nearMiss(), tc.lost, tc.nearMiss, h)
			}
		})
	}
	// Under three content words there is no tail to check, and the end
	// alignment needs the words before the last.
	for _, said := range []string{"", "Разбираем."} {
		if h := hear("Разбираем версию.", said, true); h.tailLost() {
			t.Errorf("a two-word text cannot lose its tail (%q: %+v)", said, h)
		}
	}
	// No content words at all: nothing to miss.
	if h := hear("Да.", "", true); h.tailLost() || h.nearMiss() || !h.lastHeard {
		t.Errorf("«Да.»: %+v", h)
	}
}

// The take the 2026-09-29 episode shipped with: «использования» lost, recall
// 0.95 with one miss and 2 of the last 3 words heard, which the tail check
// let through until the end-alignment rule.
func TestHearTailEpisodeTurn28(t *testing.T) {
	text := ForSpeech("Фоновая работа «проактивного исследования» съедает квоту быстрее, чем интерактивный чат. " +
		"Вот и замысел: снизить цены на API, но урезать ценность подписок, чтобы пользователь переходил на оплату по факту использования.")
	said := "Фоновая работа проактивного исследования съедает квоту быстрее, чем интерактивный чат. " +
		"Вот и замысел – снизить цены на API, но урезать ценность подписок, чтобы пользователь переходил на оплату по факту."
	h := hear(text, said, qaRussian.skipBrandWords)
	if h.missed() != 1 || h.recall() < minRecall || h.tailHeard != 2 || h.tail != 3 {
		t.Fatalf("hearing %+v: the test needs the take that passed recall and the old tail rule", h)
	}
	if !h.tailLost() || !h.endsEarly || h.lastHeard {
		t.Errorf("hearing %+v: want the lost last word caught", h)
	}
	// The same transcript with the end spoken passes.
	if h := hear(text, said[:len(said)-len(".")]+" использования.", true); h.tailLost() || h.missed() != 0 {
		t.Errorf("complete take: %+v", h)
	}
}

func TestPitchBands(t *testing.T) {
	ref := tts.Voice{Name: "ref:ruls-2826"}
	cases := []struct {
		p     QAProfile
		voice tts.Voice
		hz    float64
		off   bool
		has   bool
	}{
		// The drifted episode line measured 211 Hz; the male voice's 350
		// other takes of ≥ 40 runes 108–194.
		{qaRussian, ref, 194, false, true},
		{qaRussian, ref, 200, false, true},
		{qaRussian, ref, 211, true, true},
		{qaRussian, ref, 90, false, true}, // lower is no drift toward Марина
		{qaRussian, ref, 0, false, true},  // nothing voiced: not checked
		{qaRussian, tts.ServerVoice("albus865"), 198, false, true},
		{qaRussian, tts.ServerVoice("albus865"), 150, true, true},
		{qaRussian, tts.ServerVoice("albus865"), 400, false, true},
		{qaRussian, tts.ServerVoice("Albus865"), 150, true, true}, // the server takes any case
		{qaRussian, tts.ServerVoice("aiden"), 300, false, false},
		{qaGerman, ref, 300, false, false},
	}
	for _, tc := range cases {
		b, ok := tc.p.voiceBand(tc.voice)
		if ok != tc.has || b.outside(tc.hz) != tc.off {
			t.Errorf("%s %s at %.0f Hz: band %+v (%v), outside %v; want %v, %v", tc.p.Name(), tc.voice, tc.hz, b, ok, b.outside(tc.hz), tc.has, tc.off)
		}
	}
}

// A take whose pitch left its voice's band is retried; under
// rateCheckMinRunes the check is off, and a voice without a band is never
// checked.
func TestRenderVoiceDrift(t *testing.T) {
	ref, err := tts.NewReference(audio.EncodeWAV(make([]int16, 2*tts.SampleRate), tts.SampleRate), "текст")
	if err != nil {
		t.Fatal(err)
	}
	show := Show{Name: "Шоу", Hosts: [2]Host{
		{Name: "Марина", Voice: tts.ServerVoice("albus865")},
		{Name: "Олег", Voice: tts.Voice{Name: "ref:ruls-2826", Ref: ref}},
	}}
	const short = "Но это выгодно?" // under rateCheckMinRunes
	cases := []struct {
		name     string
		host     int
		turn     string
		takes    []renderTake
		qa       QAProfile
		requests int
	}{
		{"male voice drifts up", 1, renderSentence, []renderTake{{hz: 240}, {}}, qaRussian, 2},
		{"female voice drifts down", 0, renderSentence, []renderTake{{hz: 150}, {}}, qaRussian, 2},
		{"in band", 1, renderSentence, []renderTake{{hz: 185}}, qaRussian, 1},
		{"short line", 1, short, []renderTake{{hz: 240}}, qaRussian, 1},
		{"no band", 1, renderSentence, []renderTake{{hz: 240}}, qaGerman, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRenderFakeTTS()
			text := speechText(tc.turn)
			fake.takes[text] = tc.takes
			r := NewRenderer(fake, show, renderLogger(), WithQAProfile(tc.qa), WithTranscriber(&renderFakeSTT{tts: fake}))
			script := Script{Segments: []Segment{{Turns: []Turn{{Host: tc.host, Text: tc.turn}}}}}
			_, _, st, err := r.RenderWithStats(context.Background(), script)
			if err != nil {
				t.Fatal(err)
			}
			if st.Requests != tc.requests || st.Rejected[reasonVoice] != tc.requests-1 || st.LeastBad != 0 {
				t.Errorf("requests %d, rejected %v, least bad %d; want %d requests", st.Requests, st.Rejected, st.LeastBad, tc.requests)
			}
			// The kept take's pitch is on record.
			want := tc.takes[len(tc.takes)-1].hz
			if want == 0 {
				want = renderVoiceHz(show.Hosts[tc.host].Voice)
			}
			if len(st.ChunkQA) != 1 || math.Abs(st.ChunkQA[0].PitchHz-want) > want*0.02 {
				t.Errorf("chunk QA %+v, want the kept take's pitch %.0f Hz", st.ChunkQA, want)
			}
		})
	}
	// Every take drifted: the chunk is still said, by its least-bad take.
	fake := newRenderFakeTTS()
	fake.takes[speechText(renderSentence)] = []renderTake{{hz: 240}}
	r := NewRenderer(fake, show, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))
	_, _, st, err := r.RenderWithStats(context.Background(), Script{Segments: []Segment{{Turns: []Turn{{Host: 1, Text: renderSentence}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Requests != chunkAttempts || st.LeastBad != 1 || st.DroppedChunks != 0 || st.ChunkQA[0].Kept != keptLeastBad {
		t.Errorf("stats %+v", st)
	}
}

// The least-bad take keeps its end first, then its voice: a drifted voice is
// heard, but the text is all there; a lost end drops text without a trace.
func TestBestAcceptableRanksVoiceAfterTail(t *testing.T) {
	drifted := candidate{reasons: []string{reasonVoice}, recall: 1, dur: time.Second}
	mumbled := candidate{reasons: []string{reasonRecall}, recall: 0.6, dur: time.Second}
	cut := candidate{reasons: []string{reasonTail}, recall: 0.9, dur: time.Second}
	cases := []struct {
		takes []candidate
		want  string
	}{
		{[]candidate{drifted, mumbled}, reasonRecall},
		{[]candidate{mumbled, drifted}, reasonRecall},
		{[]candidate{cut, drifted}, reasonVoice},
		{[]candidate{drifted, cut}, reasonVoice},
	}
	for _, tc := range cases {
		best, ok := bestAcceptable(tc.takes)
		if !ok || best.reasons[0] != tc.want {
			t.Errorf("bestAcceptable(%v) = %v, want the %s take", reasonsOf(tc.takes), best.reasons, tc.want)
		}
	}
}

// The thresholds that differ between the models change what a render
// rejects.
func TestRenderProfilesDiffer(t *testing.T) {
	text := speechText(renderSentence)
	runes := utf8.RuneCountInString(text)
	// A take at ~21.4 runes/s once trimmed (the trim keeps 140 ms around the
	// speech): too fast for the Russian model, fine for the German one.
	const brisk = 22.2
	toneMs := round10(int(float64(runes) * 1000 / brisk))
	if rate := float64(runes) / (float64(toneMs+keptMarginMs) / 1000); rate <= 21 || rate > 22 {
		t.Fatalf("test take at %.2f runes/s, want 21–22", rate)
	}
	cases := []struct {
		name     string
		turn     string
		take     renderTake
		qa       QAProfile
		requests int
		reason   string
	}{
		{"21.4 runes/s, Russian", renderSentence, renderTake{rate: brisk}, qaRussian, 2, reasonFast},
		{"21.4 runes/s, German", renderSentence, renderTake{rate: brisk}, qaGerman, 1, ""},
		// 2 of 3 content words heard: the Russian model needs two misses,
		// the German one rejects any recall under 0.75. (The missed word is
		// not the last: «Разбираем новую.» would be a take that stopped
		// early, which the Russian tail check rejects.)
		{"one word missed, Russian", "Разбираем новую версию.", renderTake{heard: "Разбираем версию."}, qaRussian, 1, ""},
		{"one word missed, German", "Разбираем новую версию.", renderTake{heard: "Разбираем версию."}, qaGerman, 2, reasonRecall},
		{"stopped a word short, Russian", "Разбираем новую версию.", renderTake{heard: "Разбираем новую."}, qaRussian, 2, reasonTail},
		{"stopped a word short, German", "Разбираем новую версию.", renderTake{heard: "Разбираем новую."}, qaGerman, 2, reasonRecall},
		// The tail check is the Russian model's.
		{"lost its end, German", renderSentence, renderTake{heard: "Сегодня мы разбираем новую версию компилятора и её влияние на скорость"}, qaGerman, 1, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRenderFakeTTS()
			fake.takes[speechText(tc.turn)] = []renderTake{tc.take, {}}
			r := NewRenderer(fake, renderShow, renderLogger(), WithQAProfile(tc.qa), WithTranscriber(&renderFakeSTT{tts: fake}))
			_, _, st, err := r.RenderWithStats(context.Background(), oneTurn(tc.turn))
			if err != nil {
				t.Fatal(err)
			}
			if st.Requests != tc.requests || (tc.reason != "" && st.Rejected[tc.reason] != 1) {
				t.Errorf("requests %d rejected %v, want %d and %q", st.Requests, st.Rejected, tc.requests, tc.reason)
			}
		})
	}
}

// The Russian server's out-of-tokens 500. At max_new_tokens another take may
// end in time (TestRenderRejectsBadTakesAndRetries); a context that ran out
// will run out again, so the text is not sent again as is.
func TestRenderContextFull(t *testing.T) {
	t.Run("one sentence is dropped after one try", func(t *testing.T) {
		script, _ := manyTurns(24)
		script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: 0, Text: renderSentence})
		fake := newRenderFakeTTS()
		text := speechText(renderSentence)
		fake.takes[text] = []renderTake{{kind: "cutctx"}}
		r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))
		_, _, st, err := r.RenderWithStats(context.Background(), script)
		if err != nil {
			t.Fatal(err)
		}
		if fake.callsFor(text) != 1 || st.Rejected[reasonTruncated] != 1 || st.DroppedChunks != 1 || st.LeastBad != 0 {
			t.Errorf("calls %d, stats %+v", fake.callsFor(text), st)
		}
	})
	t.Run("several sentences are re-split", func(t *testing.T) {
		text := speechText(resplitTurn)
		fake := newRenderFakeTTS()
		fake.takes[text] = []renderTake{{kind: "cutctx"}}
		r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(&renderFakeSTT{tts: fake}))
		_, _, st, err := r.RenderWithStats(context.Background(), oneTurn(resplitTurn))
		if err != nil {
			t.Fatal(err)
		}
		if fake.callsFor(text) != 1 || st.Resplit != 1 || st.DroppedChunks != 0 || st.Requests != 1+len(Sentences(text)) {
			t.Errorf("whole chunk sent %d times, stats %+v", fake.callsFor(text), st)
		}
	})
}

// A reference voice travels in the request: the server never lists it, and
// the preflight must not demand it. The voices list is still fetched as the
// health check, and server voices are still checked.
func TestRendererPreflightReferenceVoice(t *testing.T) {
	ref, err := tts.NewReference(audio.EncodeWAV(make([]int16, 2*tts.SampleRate), tts.SampleRate), "текст")
	if err != nil {
		t.Fatal(err)
	}
	show := Show{Name: "Шоу", Hosts: [2]Host{
		{Name: "Марина", Voice: tts.ServerVoice("albus865")},
		{Name: "Олег", Voice: tts.Voice{Name: "ref:ruls-2826", Ref: ref}},
	}}
	ok := &voicedTTS{renderFakeTTS: newRenderFakeTTS(), voices: []string{"albus865", "default"}}
	if err := NewRenderer(ok, show, renderLogger()).Preflight(context.Background()); err != nil || ok.calls != 1 {
		t.Errorf("err = %v after %d voices calls, want none after 1", err, ok.calls)
	}
	missing := &voicedTTS{renderFakeTTS: newRenderFakeTTS(), voices: []string{"default"}}
	if err := NewRenderer(missing, show, renderLogger()).Preflight(context.Background()); err == nil || !strings.Contains(err.Error(), `"albus865" of host Марина`) {
		t.Errorf("err = %v, want the missing server voice named", err)
	}
}

// The renderer passes each host's voice, reference included, to the speaker.
func TestRenderSpeaksWithEachHostsVoice(t *testing.T) {
	ref, err := tts.NewReference(audio.EncodeWAV(make([]int16, 2*tts.SampleRate), tts.SampleRate), "текст")
	if err != nil {
		t.Fatal(err)
	}
	show := Show{Name: "Шоу", Hosts: [2]Host{
		{Name: "Марина", Voice: tts.ServerVoice("albus865")},
		{Name: "Олег", Voice: tts.Voice{Name: "ref:ruls-2826", Ref: ref}},
	}}
	script, texts := manyTurns(4)
	fake := &voiceRecorder{renderFakeTTS: newRenderFakeTTS(), got: map[string]tts.Voice{}}
	if _, _, _, err := NewRenderer(fake, show, renderLogger()).RenderWithStats(context.Background(), script); err != nil {
		t.Fatal(err)
	}
	for i, text := range texts {
		v := fake.got[text]
		if want := show.Hosts[i%2].Voice; v.Name != want.Name || v.Ref != want.Ref {
			t.Errorf("turn %d spoken as %v, want %v", i, v, want)
		}
	}
}

type voiceRecorder struct {
	*renderFakeTTS
	got map[string]tts.Voice
}

func (v *voiceRecorder) SpeakAs(ctx context.Context, text string, voice tts.Voice) (tts.Speech, error) {
	v.mu.Lock()
	v.got[text] = voice
	v.mu.Unlock()
	return v.renderFakeTTS.SpeakAs(ctx, text, voice)
}

// Every piece of text gets a QA record of the take kept (or of the failed
// takes of dropped text), in script order; a kept take whose end whisper did
// not fully hear is counted and logged.
func TestRenderChunkQA(t *testing.T) {
	const (
		nearMiss = "Второй выпуск разбирает новую версию компилятора и скорость сборки проектов."
		tooFast  = "Третий выпуск обсуждает старую версию компилятора и надёжность сборки проектов."
		silent   = "Четвёртый выпуск рассказывает про медленные тесты и долгую сборку проектов."
	)
	script, _ := manyTurns(24) // keeps one drop inside the budget
	for i, turn := range []string{renderSentence, nearMiss, resplitTurn, tooFast, silent} {
		script.Segments[0].Turns = append(script.Segments[0].Turns, Turn{Host: i % 2, Text: turn})
	}
	fake := newRenderFakeTTS()
	fake.takes[speechText(renderSentence)] = []renderTake{{heard: "Сегодня мы разбираем новую версию компилятора и её влияние на скорость сборки."}, {}}
	fake.takes[speechText(nearMiss)] = []renderTake{{heard: "Второй выпуск разбирает новую версию компилятора и скорость проектов."}}
	fake.takes[speechText(resplitTurn)] = []renderTake{{heard: "-"}}
	fake.takes[speechText(tooFast)] = []renderTake{{kind: "fast"}}
	fake.takes[speechText(silent)] = []renderTake{{kind: "silent"}}
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	r := NewRenderer(fake, renderShow, logger, WithTranscriber(&renderFakeSTT{tts: fake}))

	_, _, st, err := r.RenderWithStats(context.Background(), script)
	if err != nil {
		t.Fatal(err)
	}
	if want := 24 + 1 + 1 + 3 + 1 + 1; len(st.ChunkQA) != want {
		t.Fatalf("%d QA records, want %d", len(st.ChunkQA), want)
	}
	for i, q := range st.ChunkQA[:24] {
		if q.Chunk != i || q.Piece != 0 || q.Kept != keptOK || q.Takes != 1 || !q.Checked || q.Recall != 1 || q.NearMiss || q.Voice != renderShow.Hosts[i%2].Voice.Name {
			t.Errorf("record %d: %+v", i, q)
		}
	}
	type want struct {
		chunk, piece, takes int
		kept                string
		reasons             []string
		tailHeard, tailAll  int
		lastHeard, nearMiss bool
	}
	wants := []want{
		// Stopped a word short on the first take; the second is complete.
		{24, 0, 2, keptOK, nil, 3, 3, true, false},
		// Whisper skipped «сборки»: kept, but on record.
		{25, 0, 1, keptOK, nil, 2, 3, true, true},
		{26, 1, 1, keptOK, nil, 3, 3, true, false},
		{26, 2, 1, keptOK, nil, 3, 3, true, false},
		{26, 3, 1, keptOK, nil, 3, 3, true, false},
		{27, 0, chunkAttempts, keptLeastBad, []string{reasonFast}, 3, 3, true, false},
		{28, 0, chunkAttempts, keptDropped, []string{reasonNoSpeech}, 0, 0, false, false},
	}
	for i, w := range wants {
		q := st.ChunkQA[24+i]
		if q.Chunk != w.chunk || q.Piece != w.piece || q.Takes != w.takes || q.Kept != w.kept ||
			!slices.Equal(q.Reasons, w.reasons) || q.TailHeard != w.tailHeard || q.TailTotal != w.tailAll ||
			q.LastHeard != w.lastHeard || q.NearMiss != w.nearMiss {
			t.Errorf("record %d: %+v\nwant %+v", 24+i, q, w)
		}
	}
	if q := st.ChunkQA[25]; q.Missed != 1 || q.Recall >= 1 || q.Heard == "" || q.Text != speechText(nearMiss) || math.Abs(q.PitchHz-renderVoiceHz(renderShow.Hosts[1].Voice)) > 3 {
		t.Errorf("near miss record %+v", q)
	}
	if q := st.ChunkQA[len(st.ChunkQA)-1]; q.Checked || q.Recall != -1 || q.Heard != "" || q.PitchHz != 0 {
		t.Errorf("dropped record %+v", q)
	}
	// Tail rejections: the take that stopped a word short, and the whole
	// takes of the re-split chunk, of which whisper heard nothing.
	if st.TailNearMiss != 1 || st.Rejected[reasonTail] != 1+chunkAttempts || st.DroppedChunks != 1 || st.LeastBad != 1 || st.Resplit != 1 {
		t.Errorf("near misses %d, rejected %v, dropped %d, least bad %d, resplit %d",
			st.TailNearMiss, st.Rejected, st.DroppedChunks, st.LeastBad, st.Resplit)
	}
	if n := strings.Count(logs.String(), "take kept although whisper missed a word at its end"); n != 1 {
		t.Errorf("near miss logged %d times, want once:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "tail_near_miss=1") {
		t.Errorf("the render log line lacks the near-miss count:\n%s", logs.String())
	}

	// Without whisper the records say so.
	fake = newRenderFakeTTS()
	_, _, st, err = NewRenderer(fake, renderShow, renderLogger()).RenderWithStats(context.Background(), oneTurn(renderSentence))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ChunkQA) != 1 || st.ChunkQA[0].Checked || st.ChunkQA[0].Recall != -1 || st.ChunkQA[0].NearMiss || st.ChunkQA[0].PitchHz == 0 {
		t.Errorf("records without whisper %+v", st.ChunkQA)
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent writers.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
