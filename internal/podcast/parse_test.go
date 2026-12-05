package podcast

import (
	"reflect"
	"testing"
)

var scriptTestNames = [2]string{"Марина", "Олег"}

func TestParseDialogue(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		want      []Turn
		unknown   int
		preamble  int
		nonstd    int
		continued int
	}{
		{
			name: "plain lines",
			raw:  "A: Привет всем, это наш выпуск.\nB: Привет, рад быть здесь снова.",
			want: []Turn{{0, "Привет всем, это наш выпуск."}, {1, "Привет, рад быть здесь снова."}},
		},
		{
			name: "blank lines between turns (163 of 166 segments)",
			raw:  "A: Первая реплика ведущей.\n\n\nB: Ответ ведущего здесь.\n\n",
			want: []Turn{{0, "Первая реплика ведущей."}, {1, "Ответ ведущего здесь."}},
		},
		{
			name:   "Cyrillic А/В/Б labels",
			raw:    "А: Кириллическая А в метке.\nВ: Кириллическая В в метке.\nБ: А тут вообще Б.",
			want:   []Turn{{0, "Кириллическая А в метке."}, {1, "Кириллическая В в метке."}, {1, "А тут вообще Б."}},
			nonstd: 3,
		},
		{
			name:   "host names and role words",
			raw:    "Марина: Я Марина.\nолег: Я Олег.\nВедущая: Снова Марина.\nВедущий: Снова Олег.\nHost A: Английская метка.",
			want:   []Turn{{0, "Я Марина."}, {1, "Я Олег."}, {0, "Снова Марина."}, {1, "Снова Олег."}, {0, "Английская метка."}},
			nonstd: 5,
		},
		{
			name: "bold labels and a parenthetical",
			raw:  "**A:** Жирная метка.\n**B**: Жирная без двоеточия внутри.\n__A__: Подчёркнутая.\nB (с сомнением): Ну не знаю.",
			want: []Turn{{0, "Жирная метка."}, {1, "Жирная без двоеточия внутри."}, {0, "Подчёркнутая."}, {1, "Ну не знаю."}},
		},
		{
			name:      "unlabeled line continues the previous turn",
			raw:       "A: Длинная реплика, которую модель\nперенесла на вторую строку.\nB: Понятно.",
			want:      []Turn{{0, "Длинная реплика, которую модель перенесла на вторую строку."}, {1, "Понятно."}},
			continued: 1,
		},
		{
			name:    "unknown labels are dropped, never spoken",
			raw:     "A: Начало.\nПримечание: это служебная строка.\nМузыка: играет джингл.\nB: Конец.",
			want:    []Turn{{0, "Начало."}, {1, "Конец."}},
			unknown: 2,
		},
		{
			name:     "preamble without a label is dropped",
			raw:      "Вот сценарий выпуска\nA: Первая реплика.\nB: Вторая реплика.",
			want:     []Turn{{0, "Первая реплика."}, {1, "Вторая реплика."}},
			preamble: 1,
		},
		{
			name: "markdown junk: fences, rules, headings, bullets, numbering, quotes",
			raw:  "```\n## Открытие\n---\n- A: Реплика из списка.\n2. B: Нумерованная реплика.\n> A: Цитата.\n* * *\n```",
			want: []Turn{{0, "Реплика из списка."}, {1, "Нумерованная реплика."}, {0, "Цитата."}},
		},
		{
			name: "same host twice is not merged",
			raw:  "A: Одна мысль.\nA: Другая мысль.",
			want: []Turn{{0, "Одна мысль."}, {0, "Другая мысль."}},
		},
		{
			name: "empty body is skipped, CRLF handled",
			raw:  "A:\r\nB: Текст после пустой реплики.\r\n",
			want: []Turn{{1, "Текст после пустой реплики."}},
		},
		{
			name: "colon inside the body is content",
			raw:  "B: Возражение: запрещать нужно не инструмент.",
			want: []Turn{{1, "Возражение: запрещать нужно не инструмент."}},
		},
		{
			name: "full-width colon",
			raw:  "A：Полноширинное двоеточие.",
			want: []Turn{{0, "Полноширинное двоеточие."}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, st := parseDialogue(tc.raw, scriptTestNames)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("turns:\n got %#v\nwant %#v", got, tc.want)
			}
			if len(st.unknown) != tc.unknown {
				t.Errorf("unknown = %d (%q), want %d", len(st.unknown), st.unknown, tc.unknown)
			}
			if st.preambleDropped != tc.preamble {
				t.Errorf("preamble = %d, want %d", st.preambleDropped, tc.preamble)
			}
			if tc.nonstd != 0 && st.nonstandard != tc.nonstd {
				t.Errorf("nonstandard = %d, want %d", st.nonstandard, tc.nonstd)
			}
			if st.continuation != tc.continued {
				t.Errorf("continuation = %d, want %d", st.continuation, tc.continued)
			}
		})
	}
}

func TestSpeakerOf(t *testing.T) {
	for label, want := range map[string]int{"A": 0, "a": 0, "А": 0, "B": 1, "В": 1, "Б": 1, "МАРИНА": 0, "Олег": 1} {
		got, ok := speakerOf(label, scriptTestNames)
		if !ok || got != want {
			t.Errorf("speakerOf(%q) = %d,%v want %d", label, got, ok, want)
		}
	}
	for _, label := range []string{"C", "Примечание", "Ирина", ""} {
		if _, ok := speakerOf(label, scriptTestNames); ok {
			t.Errorf("speakerOf(%q) accepted", label)
		}
	}
}
