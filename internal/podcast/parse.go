package podcast

import (
	"regexp"
	"strings"
)

// The writer answers in "A: …" / "B: …" lines, not JSON: JSON lost a whole
// section in 1 of 10 calls (`{"speaker":"B":"То есть…`), the line format failed
// 0 of 166 segment outputs. The only deviations seen were blank lines between
// turns (163 of 166 segments) and Cyrillic labels А/В/Б (2 segments — the first
// parser dropped them and silently lost half a closing). The rest of the
// tolerance below covers shapes other models produce.
var (
	dlgFenceRe   = regexp.MustCompile("^\\s*```")
	dlgRuleRe    = regexp.MustCompile(`^\s*(?:[-*_=]\s*){3,}$`)
	dlgHeadingRe = regexp.MustCompile(`^\s*#{1,6}\s`)
	// Leading list/quote decoration before a speaker label: "- ", "* ", "• ",
	// "12. ", "12) ", "> ".
	dlgDecorRe = regexp.MustCompile(`^\s*(?:[-*•+–>]\s+|\d{1,3}[.)]\s+)`)
	// "Label:" at line start: up to 24 letters (two words at most), optionally
	// bold and with a parenthetical ("Марина (задумчиво):").
	dlgLabelRe = regexp.MustCompile(`^\s*(?:\*\*|__)?\s*(\p{L}{1,24}(?: \p{L}{1,23})?)\s*(?:\([^)]{0,40}\))?\s*(?:\*\*|__)?\s*[:：]\s*(?:\*\*|__)?\s*(.*)$`)
)

// dialogueStats counts what the tolerant parser had to do; the writer uses it
// to decide on a regeneration and logs it.
type dialogueStats struct {
	turns           int
	empty           int
	fenceOrRule     int
	heading         int
	decorated       int
	nonstandard     int // a label other than plain Latin A/B
	emptyTurn       int
	continuation    int
	preambleDropped int
	unknown         []string // lines with a label that is not a host: dropped, never spoken
}

// parseDialogue turns the writer's answer into turns. names are the hosts'
// configured names, accepted as labels next to A/B.
//
// A line without a label continues the previous turn (the model wrapped a long
// turn). Consecutive turns by the same host are kept apart: merging them hides
// a mislabelled line, and the renderer gives them the same-speaker pause anyway.
func parseDialogue(raw string, names [2]string) ([]Turn, dialogueStats) {
	var turns []Turn
	var st dialogueStats
	raw = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(raw)
	for _, l := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(l)
		switch {
		case line == "":
			st.empty++
			continue
		case dlgFenceRe.MatchString(line) || dlgRuleRe.MatchString(line):
			st.fenceOrRule++
			continue
		case dlgHeadingRe.MatchString(line):
			st.heading++
			continue
		}
		line2 := dlgDecorRe.ReplaceAllString(line, "")
		if m := dlgLabelRe.FindStringSubmatch(line2); m != nil {
			host, ok := speakerOf(m[1], names)
			if !ok {
				// "Примечание: …", "Музыка: …", a third speaker: never spoken.
				st.unknown = append(st.unknown, line)
				continue
			}
			if line2 != line {
				st.decorated++
			}
			if lbl := strings.ToLower(strings.TrimSpace(m[1])); lbl != "a" && lbl != "b" {
				st.nonstandard++
			}
			body := strings.TrimSpace(m[2])
			if body == "" {
				st.emptyTurn++
				continue
			}
			turns = append(turns, Turn{Host: host, Text: body})
			st.turns++
			continue
		}
		if len(turns) == 0 {
			st.preambleDropped++
			continue
		}
		turns[len(turns)-1].Text += " " + line
		st.continuation++
	}
	return turns, st
}

// speakerOf maps a label to a host. Cyrillic А (U+0410) and В (U+0412) look
// exactly like Latin A and B, and one closing used «Б» for B.
func speakerOf(label string, names [2]string) (int, bool) {
	l := strings.ToLower(strings.TrimSpace(label))
	switch l {
	case "a", "а", "host a", "ведущая":
		return 0, true
	case "b", "в", "б", "host b", "ведущий":
		return 1, true
	}
	for i, n := range names {
		if n = strings.TrimSpace(n); n != "" && strings.EqualFold(l, n) {
			return i, true
		}
	}
	return 0, false
}
