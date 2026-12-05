package agent

import "testing"

func TestHasForeignScript(t *testing.T) {
	cases := map[string]bool{
		"剔除нула из бюджета":          true, // Chinese morpheme spliced into a Russian word
		"これはテスト":                     true, // Japanese
		"한국어 텍스트":                    true, // Korean
		"Обычный русский текст":      false,
		"Russian with API and CI/CD": false,
		"комментариев 0":             false, // digits/Cyrillic only — not a script issue
	}
	for in, want := range cases {
		if got := hasForeignScript(in); got != want {
			t.Errorf("hasForeignScript(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestHasEmptyDiscussionFiller(t *testing.T) {
	positives := []string{
		"Обсуждение только началось",
		"обсуждение ещё не началось",
		"обсуждение пока набирает обороты",
		"В треде пока 0 комментариев",
		"комментариев нет",
		"комментариев: 0",
		"0 комментариев",
		"без комментариев",
		"комментариев мало",
		"обсуждение скудное",
	}
	for _, in := range positives {
		if !hasEmptyDiscussionFiller(in) {
			t.Errorf("hasEmptyDiscussionFiller(%q) = false, want true", in)
		}
	}

	negatives := []string{
		"В комментариях обсуждают архитектуру решения",
		"Комментаторы спорят о бенчмарках",
		"TL;DR: новый релиз ускоряет сборку в 2 раза",
		"Ссылки по теме: ...",
	}
	for _, in := range negatives {
		if hasEmptyDiscussionFiller(in) {
			t.Errorf("hasEmptyDiscussionFiller(%q) = true, want false", in)
		}
	}
}
