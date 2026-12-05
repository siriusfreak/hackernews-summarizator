package podcast

import (
	"embed"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The prompts are the final r4 versions, kept verbatim in files so a prompt
// change is a reviewable diff of text, not of Go string literals. Every rule in
// them was added to fix a measured defect; see the r4 findings before editing.
//
//go:embed prompts/*.txt prompts/targets.json
var promptFiles embed.FS

// scriptPrompts is loaded once; a broken embedded prompt is a build defect,
// so it panics at start-up like a bad regexp would.
var scriptPrompts = mustLoadPrompts()

type promptSet struct {
	header, opening, section, closing, rules, judge, fix, glossary string
	// speechRules is the ПРАВИЛА block of rules.txt, reused in the fix prompt
	// so a rewritten line obeys the same measured TTS rules as the original.
	speechRules string
	// openingDaily and openingStory are step 2 of the opening (what the
	// episode is about), the one instruction that differs between a daily
	// review and a one-story deep dive; the framings carry them.
	openingDaily, openingStory, openingReport string
	targets                                   promptTargets
}

// promptTargets are the per-segment length targets ("6 to 8" turns …). The
// per-section character target is a weak control (sections come out at
// 1.0–1.3× the length of their source text); turn counts are what the model
// actually follows.
type promptTargets struct {
	Opening      string `json:"opening"`
	Section      string `json:"section"`
	SectionChars string `json:"section_chars"`
	Closing      string `json:"closing"`
}

func mustLoadPrompts() promptSet {
	p, err := loadPrompts()
	if err != nil {
		panic("podcast: " + err.Error())
	}
	return p
}

func loadPrompts() (promptSet, error) {
	read := func(name string) (string, error) {
		b, err := promptFiles.ReadFile("prompts/" + name)
		if err != nil {
			return "", fmt.Errorf("read prompt %s: %w", name, err)
		}
		return string(b), nil
	}
	var p promptSet
	for name, dst := range map[string]*string{
		"header.txt": &p.header, "opening.txt": &p.opening, "section.txt": &p.section,
		"closing.txt": &p.closing, "rules.txt": &p.rules, "judge.txt": &p.judge, "fix.txt": &p.fix,
		"glossary.txt": &p.glossary, "opening_daily.txt": &p.openingDaily, "opening_story.txt": &p.openingStory, "opening_report.txt": &p.openingReport,
	} {
		s, err := read(name)
		if err != nil {
			return promptSet{}, err
		}
		*dst = s
	}
	// The opening steps are inserted into opening.txt mid-list, where the
	// file's own final newline would add a blank line.
	p.openingDaily = strings.TrimRight(p.openingDaily, "\n")
	p.openingStory = strings.TrimRight(p.openingStory, "\n")
	p.openingReport = strings.TrimRight(p.openingReport, "\n")
	raw, err := read("targets.json")
	if err != nil {
		return promptSet{}, err
	}
	if err := json.Unmarshal([]byte(raw), &p.targets); err != nil {
		return promptSet{}, fmt.Errorf("parse targets.json: %w", err)
	}
	for _, t := range []string{p.targets.Opening, p.targets.Section, p.targets.Closing} {
		if minTurnsOf(t) <= 0 {
			return promptSet{}, fmt.Errorf("targets.json: turn target %q has no leading number", t)
		}
	}
	p.speechRules, err = extractSpeechRules(p.rules)
	if err != nil {
		return promptSet{}, err
	}
	return p, nil
}

const (
	speechRulesStart = "ПРАВИЛА ДЛЯ СИНТЕЗАТОРА РЕЧИ"
	speechRulesEnd   = "HOW A GOOD CONVERSATION SOUNDS"
)

// extractSpeechRules cuts the numbered TTS rules out of rules.txt (the lines
// after the ПРАВИЛА heading, up to the conversation section).
func extractSpeechRules(rules string) (string, error) {
	i := strings.Index(rules, speechRulesStart)
	j := strings.Index(rules, speechRulesEnd)
	if i < 0 || j < i {
		return "", fmt.Errorf("rules.txt: speech rules block not found")
	}
	block := rules[i:j]
	nl := strings.Index(block, "\n")
	if nl < 0 {
		return "", fmt.Errorf("rules.txt: speech rules block is empty")
	}
	out := strings.TrimSpace(block[nl+1:])
	if out == "" {
		return "", fmt.Errorf("rules.txt: speech rules block is empty")
	}
	return out, nil
}

// minTurnsOf reads the lower bound of a "6 to 8" target.
func minTurnsOf(target string) int {
	f := strings.Fields(target)
	if len(f) == 0 {
		return 0
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return 0
	}
	return n
}

var placeholderRe = regexp.MustCompile(`\{\{([A-Z_]+)\}\}`)

// fillPrompt substitutes {{NAME}} placeholders in one pass, so text inserted
// from the article is never re-scanned for placeholders. A placeholder the
// template needs but vals lacks is an error, not a silent "{{X}}" sent to the
// model.
func fillPrompt(tpl string, vals map[string]string) (string, error) {
	var missing []string
	seen := map[string]bool{}
	for _, m := range placeholderRe.FindAllStringSubmatch(tpl, -1) {
		if _, ok := vals[m[1]]; !ok && !seen[m[1]] {
			missing = append(missing, m[1])
		}
		seen[m[1]] = true
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", fmt.Errorf("unfilled prompt placeholders: %s", strings.Join(missing, ", "))
	}
	pairs := make([]string, 0, 2*len(vals))
	for k, v := range vals {
		pairs = append(pairs, "{{"+k+"}}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tpl), nil
}
