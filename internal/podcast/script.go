// Package podcast turns a stored digest into a two-host audio episode.
//
// The script half (script.go, writer.go and their neighbours) rewrites the
// article as a dialogue written for the ear: a per-episode glossary that fixes
// one spoken form for every Latin name, one LLM call per part of the article,
// a separate judge model that flags invented specifics, targeted rewrites of
// the flagged lines and a deterministic cleanup. Every speech rule
// in it was measured on the in-cluster TTS: digits, Latin names, abbreviations
// and markup are what the synthesizer misreads, so the script must not carry
// them.
package podcast

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"hackernews-summarizator/internal/tts"
)

// Host is one voice of the show.
type Host struct {
	Name string // spoken name, e.g. "Марина"; also the label in Script.String
	// Voice is the TTS voice: one the server offers by name ("albus865"), or
	// a reference recording cloned per request (see package voices).
	Voice tts.Voice
}

// Show is the fixed cast of the podcast.
type Show struct {
	Name  string  // spoken show name used in the greeting, e.g. «Дайджест Хакер Ньюс»
	Hosts [2]Host // [0] = host A (female), [1] = host B (male)
}

// Turn is one uninterrupted line of one host.
type Turn struct {
	Host int // 0 or 1, an index into Show.Hosts
	Text string
}

// Segment is one part of the episode (opening, a topic, closing). The renderer
// puts a longer pause between segments.
type Segment struct{ Turns []Turn }

// Script is a whole episode.
type Script struct {
	Segments []Segment
	// Names label the turns in String. Write and ParseScript fill them from
	// the show; a zero value falls back to "A"/"B" so a hand-built Script
	// still prints.
	Names [2]string
}

// String renders "Имя: реплика" per turn and a blank line between segments —
// the form stored in the database and read back by ParseScript.
func (s Script) String() string {
	var b strings.Builder
	first := true
	for _, seg := range s.Segments {
		if len(seg.Turns) == 0 {
			continue
		}
		if !first {
			b.WriteString("\n")
		}
		first = false
		for _, t := range seg.Turns {
			b.WriteString(s.label(t.Host))
			b.WriteString(": ")
			b.WriteString(t.Text)
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s Script) label(host int) string {
	if host < 0 || host > 1 {
		host = 0
	}
	if n := strings.TrimSpace(s.Names[host]); n != "" {
		return n
	}
	return [2]string{"A", "B"}[host]
}

// Runes is the number of spoken characters. The assembled episode runs at
// about 754 runes per minute, so this is the length check before any audio
// exists.
func (s Script) Runes() int {
	n := 0
	for _, seg := range s.Segments {
		for _, t := range seg.Turns {
			n += utf8.RuneCountInString(t.Text)
		}
	}
	return n
}

// NumTurns counts the turns of all segments.
func (s Script) NumTurns() int {
	n := 0
	for _, seg := range s.Segments {
		n += len(seg.Turns)
	}
	return n
}

// ParseScript reads the String form back: "Имя: реплика" lines, a blank line
// between segments. Labels may be the show's host names or A/B. Unlike the
// parser for model output, an unknown label is an error here: a stored or
// hand-edited script with a typo in a name should fail loudly, not lose a line.
func ParseScript(text string, show Show) (Script, error) {
	names := [2]string{show.Hosts[0].Name, show.Hosts[1].Name}
	s := Script{Names: names}
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)

	var block []string
	flush := func() error {
		if len(block) == 0 {
			return nil
		}
		turns, st := parseDialogue(strings.Join(block, "\n"), names)
		block = nil
		if len(st.unknown) > 0 {
			return fmt.Errorf("unknown speaker label in line %q", st.unknown[0])
		}
		if st.preambleDropped > 0 {
			return fmt.Errorf("a segment starts with a line without a speaker label")
		}
		if len(turns) > 0 {
			s.Segments = append(s.Segments, Segment{Turns: turns})
		}
		return nil
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			if err := flush(); err != nil {
				return Script{}, err
			}
			continue
		}
		block = append(block, line)
	}
	if err := flush(); err != nil {
		return Script{}, err
	}
	if s.NumTurns() == 0 {
		return Script{}, fmt.Errorf("script has no turns")
	}
	return s, nil
}
