package podcast

import (
	"reflect"
	"testing"

	"hackernews-summarizator/internal/tts"
)

var scriptTestShow = Show{
	Name:  "Дайджест Хакер Ньюс",
	Hosts: [2]Host{{Name: "Марина", Voice: tts.ServerVoice("vivian")}, {Name: "Олег", Voice: tts.ServerVoice("aiden")}},
}

func TestScriptStringAndParseRoundTrip(t *testing.T) {
	s := Script{
		Names: scriptTestNames,
		Segments: []Segment{
			{Turns: []Turn{{0, "Привет, это «Дайджест Хакер Ньюс»."}, {1, "Привет, я Олег."}}},
			{},
			{Turns: []Turn{{0, "Первая тема: подписки."}, {1, "Звучит дорого, если честно."}, {1, "И ещё одно."}}},
		},
	}
	want := "Марина: Привет, это «Дайджест Хакер Ньюс».\nОлег: Привет, я Олег.\n\n" +
		"Марина: Первая тема: подписки.\nОлег: Звучит дорого, если честно.\nОлег: И ещё одно."
	if got := s.String(); got != want {
		t.Fatalf("String():\n%s\nwant:\n%s", got, want)
	}
	wantRunes := 0
	for _, seg := range s.Segments {
		for _, turn := range seg.Turns {
			wantRunes += len([]rune(turn.Text))
		}
	}
	if got := s.Runes(); got != wantRunes || got != 109 {
		t.Errorf("Runes() = %d, want %d", got, wantRunes)
	}
	if s.NumTurns() != 5 {
		t.Errorf("NumTurns() = %d", s.NumTurns())
	}

	back, err := ParseScript(want, scriptTestShow)
	if err != nil {
		t.Fatal(err)
	}
	s.Segments = append(s.Segments[:1], s.Segments[2:]...) // the empty segment is not stored
	if !reflect.DeepEqual(back, s) {
		t.Fatalf("round trip:\n got %#v\nwant %#v", back, s)
	}
}

func TestScriptStringWithoutNames(t *testing.T) {
	s := Script{Segments: []Segment{{Turns: []Turn{{0, "Раз."}, {1, "Два."}}}}}
	if got := s.String(); got != "A: Раз.\nB: Два." {
		t.Errorf("got %q", got)
	}
}

func TestParseScriptErrors(t *testing.T) {
	for name, text := range map[string]string{
		"unknown label": "Марина: Привет.\nИрина: Кто это?",
		"no label":      "Просто текст без меток.",
		"empty":         "\n\n",
	} {
		if _, err := ParseScript(text, scriptTestShow); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseScriptAcceptsABAndContinuations(t *testing.T) {
	s, err := ParseScript("A: Первая строка\nпродолжение.\nB: Ответ.\n\n\nA: Новый сегмент.", scriptTestShow)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Segments) != 2 || s.Segments[0].Turns[0].Text != "Первая строка продолжение." || s.Segments[1].Turns[0].Host != 0 {
		t.Fatalf("got %#v", s)
	}
}
