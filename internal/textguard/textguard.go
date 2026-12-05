// Package textguard holds deterministic checks applied to model output before
// it reaches a public channel.
package textguard

import "unicode"

// foreignScripts are writing systems that must never appear in the output.
// Chinese-trained models occasionally splice a CJK morpheme into a Russian word
// (e.g. "剔除нула"); a single such codepoint makes the message unpublishable.
var foreignScripts = []*unicode.RangeTable{
	unicode.Han,      // Chinese / CJK ideographs (also used in JP/KR)
	unicode.Hiragana, // Japanese
	unicode.Katakana, // Japanese
	unicode.Hangul,   // Korean
	unicode.Bopomofo, // Chinese phonetic
}

// HasForeignScript reports whether text contains any CJK character.
func HasForeignScript(text string) bool {
	for _, r := range text {
		if unicode.In(r, foreignScripts...) {
			return true
		}
	}
	return false
}
