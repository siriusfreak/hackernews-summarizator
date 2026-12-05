package podcast

import (
	"context"
	"testing"
)

func TestRespellForRussianTTS(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Новая модель обходит прошлые модели.", "Новая модэ́ль обходит прошлые модэ́ли."},
		{"Модель, моделью, моделей, моделям, моделями, о моделях.", "Модэ́ль, модэ́лью, модэ́лей, модэ́лям, модэ́лями, о модэ́лях."},
		// Adjacent words, a hyphenated compound, all capitals.
		{"модели модели", "модэ́ли модэ́ли"},
		{"ИИ-модели и LLM-модель", "ИИ-модэ́ли и LLM-модэ́ль"},
		{"МОДЕЛЬ", "МОДЭ́ЛЬ"},
		// Other words, and words that only contain the form, stay.
		{"Моделирование, модельный ряд, супермодель, моделька.", "Моделирование, модельный ряд, супермодель, моделька."},
		{"", ""},
		{"Без нужного слова.", "Без нужного слова."},
	}
	for _, c := range cases {
		if got := RespellForRussianTTS(c.in); got != c.want {
			t.Errorf("RespellForRussianTTS(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The respelling reaches the TTS request only: whisper writes the word as it
// is spelled, so the take is checked against the script's «модель» and
// passes on its first request.
func TestRenderRespellsOnlyTheRequest(t *testing.T) {
	const turn = "Новая модель от лаборатории обходит прошлые модели на тестах по коду."
	const sent = "Новая модэ́ль от лаборатории обходит прошлые модэ́ли на тестах по коду."
	fake := newRenderFakeTTS()
	fake.takes[sent] = []renderTake{{heard: turn}}
	ear := &renderFakeSTT{tts: fake}
	r := NewRenderer(fake, renderShow, renderLogger(), WithTranscriber(ear), WithRespell(RespellForRussianTTS))
	_, _, st, err := r.RenderWithStats(context.Background(), oneTurn(turn))
	if err != nil {
		t.Fatal(err)
	}
	if fake.callsFor(sent) != 1 || fake.callsFor(turn) != 0 {
		t.Errorf("requests: %d respelled, %d as written", fake.callsFor(sent), fake.callsFor(turn))
	}
	if st.Requests != 1 || st.Retries != 0 || st.Transcribed != 1 {
		t.Errorf("stats %+v: the take was not accepted on whisper's «модель»", st)
	}

	// Without the option the text goes as written.
	fake = newRenderFakeTTS()
	r = NewRenderer(fake, renderShow, renderLogger())
	if _, _, err := r.Render(context.Background(), oneTurn(turn)); err != nil {
		t.Fatal(err)
	}
	if fake.callsFor(turn) != 1 {
		t.Errorf("without WithRespell the request was not the script's text")
	}
}
