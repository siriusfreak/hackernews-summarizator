package digest

import "testing"

func TestStripEchoedTitle(t *testing.T) {
	title := "Агенты сбежали из песочницы, а Arch больше не доверяет AUR"

	cases := []struct {
		name  string
		intro string
		want  string
	}{
		{
			name:  "leading echo removed",
			intro: title + "\nСегодняшний день сложился в одну историю.",
			want:  "Сегодняшний день сложился в одну историю.",
		},
		{
			name:  "echo with trailing punctuation and spacing",
			intro: "  " + title + ".  \n\nСегодняшний день.",
			want:  "Сегодняшний день.",
		},
		{
			name:  "genuine opening untouched",
			intro: "Сегодняшний день сложился в одну историю.\nВторая строка.",
			want:  "Сегодняшний день сложился в одну историю.\nВторая строка.",
		},
		{
			name:  "never strips the only line",
			intro: title,
			want:  title,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripEchoedTitle(tc.intro, title); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The grounding checker over-flags: it strikes out transitions and the author's
// analysis alongside genuine fabrications. Only claims carrying a checkable
// specific may trigger a rewrite.
func TestFilterCheckable(t *testing.T) {
	kept := []string{
		"в обзоре OpenRouter GLM 5.2 с 51 баллом стоит выше V4 Pro",
		"31 июля команда Arch отключила adoption полностью",
		"$0.14 за миллион входных токенов",
		"по данным Artificial Analysis, модель набирает больше конкурентов",
		"crbug.com/487383169",
	}
	dropped := []string{
		"Внешние исследователи тоже вооружились моделями.",
		"После истории с осиротевшими пакетами AUR этот аргумент звучит уже не как эстетика минимализма",
		"Агент не создал новую угрозу, он сократил путь до компрометации.",
	}

	got := filterCheckable(append(append([]string{}, kept...), dropped...))

	if len(got) != len(kept) {
		t.Fatalf("kept %d claims, want %d: %#v", len(got), len(kept), got)
	}
	for i, want := range kept {
		if got[i] != want {
			t.Errorf("claim %d = %q, want %q", i, got[i], want)
		}
	}
}

func TestFirstParagraphStopsAtBlankLine(t *testing.T) {
	got := firstParagraph("Первый абзац.\n\nВторой абзац.")
	if got != "Первый абзац." {
		t.Errorf("got %q", got)
	}
}
