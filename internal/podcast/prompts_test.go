package podcast

import (
	"strings"
	"testing"
)

func TestPromptsLoad(t *testing.T) {
	p, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	if minTurnsOf(p.targets.Opening) != 6 || minTurnsOf(p.targets.Section) != 12 || minTurnsOf(p.targets.Closing) != 7 {
		t.Errorf("targets = %+v", p.targets)
	}
	if !strings.HasPrefix(p.speechRules, "1. Пиши только кириллицей.") ||
		!strings.HasSuffix(p.speechRules, "бери однозначные.") ||
		strings.Contains(p.speechRules, "HOW A GOOD CONVERSATION") {
		t.Errorf("speech rules block = %.80q … %q", p.speechRules, p.speechRules[len(p.speechRules)-40:])
	}
}

// Every placeholder each template uses must be filled by the writer; this is
// the list Write passes, so a renamed placeholder fails here, not in production.
func TestPromptPlaceholdersAreKnown(t *testing.T) {
	provided := map[string][]string{
		"header": {"SHOW_NAME", "HOST_A", "HOST_B"},
		"opening": {"HEADER", "RULES", "EPISODE_LABEL", "OUTLINE", "SHOW_NAME", "ARTICLE_TITLE", "INTRO_TEXT", "TARGET_TURNS",
			"OPENING_SETUP", "NAMES"},
		"section": {"HEADER", "RULES", "EPISODE_LABEL", "OUTLINE", "SECTION_TEXT", "PREVIOUS_TURNS", "SECTION_NUMBER",
			"SECTION_COUNT", "SECTION_HEADING", "TARGET_TURNS", "TARGET_CHARS", "NAMES"},
		"closing": {"HEADER", "RULES", "EPISODE_LABEL", "OUTLINE", "OUTRO_TEXT", "PREVIOUS_TURNS", "SIGNOFF_NOTE",
			"FAREWELL", "TARGET_TURNS", "NAMES", "HOST_B"},
		"judge":    {"HOST_A", "HOST_B", "EPISODE_DATE", "SOURCE", "NUMBERED_SCRIPT"},
		"fix":      {"HOST_A", "HOST_B", "SPEECH_RULES", "SOURCE", "NUMBERED_SCRIPT", "PROBLEMS", "NAMES"},
		"glossary": {"ITEMS"},
	}
	tpls := map[string]string{
		"header": scriptPrompts.header, "opening": scriptPrompts.opening, "section": scriptPrompts.section,
		"closing": scriptPrompts.closing, "judge": scriptPrompts.judge, "fix": scriptPrompts.fix,
		"glossary": scriptPrompts.glossary,
	}
	for name, tpl := range tpls {
		vals := map[string]string{}
		for _, k := range provided[name] {
			vals[k] = "x"
		}
		out, err := fillPrompt(tpl, vals)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if placeholderRe.MatchString(out) {
			t.Errorf("%s: placeholders left: %v", name, placeholderRe.FindAllString(out, -1))
		}
	}
	if strings.Contains(scriptPrompts.rules, "{{") {
		t.Error("rules.txt must be constant")
	}
}

func TestFillPrompt(t *testing.T) {
	out, err := fillPrompt("A {{X}} B {{Y}} {{X}}", map[string]string{"X": "{{Y}}", "Y": "y", "Z": "unused"})
	if err != nil || out != "A {{Y}} B y {{Y}}" {
		t.Errorf("got %q, %v (inserted text must not be re-scanned)", out, err)
	}
	if _, err := fillPrompt("{{A}} {{B}}", map[string]string{"A": "a"}); err == nil || !strings.Contains(err.Error(), "B") {
		t.Errorf("missing placeholder: %v", err)
	}
}
