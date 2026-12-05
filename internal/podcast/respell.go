package podcast

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ruRespellings are the words the Russian model (ProfileRussian) reads wrong
// as written, each form with the spelling it reads right. They go into the
// TTS request only (WithRespell): the script, the whisper check and the logs
// keep the real spelling, which is what whisper writes back.
//
// «модель» is said [мадэ́ль], with a hard д, and the model softens it, as in
// «дело». Spelled with э it reads the д hard. The stress mark goes in with
// it, on the second syllable as in every form of the word: the tts-ru-prep
// sidecar keeps a mark the text already has (RUAccent marks «модэль»
// correctly too, but an invented spelling is better not left to a guess).
// Derived words keep their spelling: «моделирование» may be said with a soft
// д, and «модельный» has not been heard wrong.
var ruRespellings = map[string]string{
	"модель":   "модэ́ль",
	"модели":   "модэ́ли",
	"моделью":  "модэ́лью",
	"моделей":  "модэ́лей",
	"моделям":  "модэ́лям",
	"моделями": "модэ́лями",
	"моделях":  "модэ́лях",
}

// RespellForRussianTTS rewrites the words of ruRespellings in text, keeping
// the case of each word (a capital first letter, or all capitals). A word is
// a run of letters, so «ИИ-модели» has the word «модели» in it and
// «супермодель» has none of them.
func RespellForRussianTTS(text string) string {
	var b strings.Builder
	start := -1 // byte offset of the current word, -1 between words
	flush := func(end int) {
		word := text[start:end]
		if rep, ok := ruRespellings[strings.ToLower(word)]; ok {
			b.WriteString(matchCase(rep, word))
		} else {
			b.WriteString(word)
		}
		start = -1
	}
	for i, r := range text {
		if unicode.IsLetter(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			flush(i)
		}
		b.WriteRune(r)
	}
	if start >= 0 {
		flush(len(text))
	}
	return b.String()
}

// matchCase gives rep the case of word: all capitals, a capital first letter,
// or lower case.
func matchCase(rep, word string) string {
	if strings.ToUpper(word) == word {
		return strings.ToUpper(rep)
	}
	first, _ := utf8.DecodeRuneInString(word)
	if unicode.IsUpper(first) {
		r, n := utf8.DecodeRuneInString(rep)
		return string(unicode.ToUpper(r)) + rep[n:]
	}
	return rep
}
