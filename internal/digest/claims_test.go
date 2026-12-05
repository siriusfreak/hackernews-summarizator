package digest

import (
	"slices"
	"testing"
)

// The 49884363 E2E section the checker flagged, with the flagged sentence in
// the middle of its paragraph.
const flockSection = "Исследователь нашёл ключ ArcGIS в коде страницы. Через него открывались слои с камерами Falcon, " +
	"датчиками Raven и сетевые шлюзы Wing. Сама компания летом 2025 заявляла «более 120 тысяч камер». " +
	"Tom's Hardware насчитал 335 701 устройство.\n\n" +
	"Второй абзац о реакции Flock. Компания потребовала убрать карту."

func TestDropClaimSentences(t *testing.T) {
	cases := []struct {
		name        string
		text        string
		claims      []string
		want        string
		wantDropped int
		wantMissing []string
	}{
		{
			name:        "only the flagged sentence goes",
			text:        flockSection,
			claims:      []string{"Сама компания летом 2025 заявляла «более 120 тысяч камер»"},
			want:        "Исследователь нашёл ключ ArcGIS в коде страницы. Через него открывались слои с камерами Falcon, датчиками Raven и сетевые шлюзы Wing. Tom's Hardware насчитал 335 701 устройство.\n\nВторой абзац о реакции Flock. Компания потребовала убрать карту.",
			wantDropped: 1,
		},
		{
			name:        "a fragment inside the sentence takes the whole sentence",
			text:        flockSection,
			claims:      []string{"летом 2025"},
			want:        "Исследователь нашёл ключ ArcGIS в коде страницы. Через него открывались слои с камерами Falcon, датчиками Raven и сетевые шлюзы Wing. Tom's Hardware насчитал 335 701 устройство.\n\nВторой абзац о реакции Flock. Компания потребовала убрать карту.",
			wantDropped: 1,
		},
		{
			name: "quotes, dashes, ё, case and spacing differ",
			text: "Первое. Он сказал: «всё — решено»  окончательно. Третье.",
			// The checker wrote straight quotes, a hyphen, е and one space.
			claims:      []string{`он сказал: "все - решено" окончательно.`},
			want:        "Первое. Третье.",
			wantDropped: 1,
		},
		{
			name:        "not found: the text stays",
			text:        flockSection,
			claims:      []string{"двести тысяч камер"},
			want:        flockSection,
			wantMissing: []string{"двести тысяч камер"},
		},
		{
			name:        "a one-sentence paragraph goes with its blank line",
			text:        "Первый абзац.\n\nСомнительный абзац из одного предложения.\n\nТретий абзац.",
			claims:      []string{"Сомнительный абзац"},
			want:        "Первый абзац.\n\nТретий абзац.",
			wantDropped: 1,
		},
		{
			name:        "a decimal and a lower-case abbreviation do not split the sentence",
			text:        "Раньше было так. Версия 3.5 т. е. «старая» вышла за 2 дня. После неё всё изменилось.",
			claims:      []string{"за 2 дня"},
			want:        "Раньше было так. После неё всё изменилось.",
			wantDropped: 1,
		},
		{
			name:        "a closing quote stays with its sentence",
			text:        "Он написал «Это конец.» Потом замолчал. Итог.",
			claims:      []string{"Это конец"},
			want:        "Потом замолчал. Итог.",
			wantDropped: 1,
		},
		{
			name:        "two claims in one sentence cut it once; a claim across two sentences cuts both",
			text:        "Раз. Два и три. Четыре. Пять.",
			claims:      []string{"Два", "три", "Четыре. Пять"},
			want:        "Раз.",
			wantDropped: 3,
		},
		{
			name:        "a bullet line is its own unit",
			text:        "Список:\n- пункт один\n- пункт два с выдумкой\n- пункт три",
			claims:      []string{"с выдумкой"},
			want:        "Список:\n- пункт один\n\n- пункт три",
			wantDropped: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, dropped, missing := dropClaimSentences(tc.text, tc.claims)
			if got != tc.want {
				t.Errorf("got\n%q\nwant\n%q", got, tc.want)
			}
			if dropped != tc.wantDropped || !slices.Equal(missing, tc.wantMissing) {
				t.Errorf("dropped %d missing %q, want %d and %q", dropped, missing, tc.wantDropped, tc.wantMissing)
			}
		})
	}
}

func TestContainsClaim(t *testing.T) {
	if !containsClaim("Ньюпорт предлагает Конгресс с правом повестки, допрос под присягой.", "конгресс с правом повестки") {
		t.Error("a folded fragment was not found")
	}
	if containsClaim("Ньюпорт предлагает расследование.", "Конгресс с правом повестки") {
		t.Error("a fragment that is not there was found")
	}
	if containsClaim("Текст.", " . ") {
		t.Error("an empty fragment matched")
	}
}
