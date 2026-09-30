package podcast

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Deterministic cleanup after the fix pass. The writer runs without reasoning
// (reasoning_effort "none": 0 of 110 calls came back empty vs 3 of 65 with
// "low"), so it cannot self-check its tics; these rules remove the ones that
// survived the prompt in the r4 runs.

var (
	// A standalone agreement sentence opening a turn («Именно. X»): 4–13 per
	// script before the trim, which removed 2–11.
	agreeSentenceRe = regexp.MustCompile(`(?i)^(?:Да,\s*)?(?:именно так|именно|вот именно|совершенно верно|точно|верно|согласен|согласна)[.!]\s+`)
	// Presenter fillers the prompt bans and the TTS distorts («Хм», «Эм»).
	fillerStartRe = regexp.MustCompile(`(?i)^(?:Итак|Ага|Ну что ж|Что ж|Хм|Эм),\s+`)
	// A confirmation question without a lexical marker. The TTS gives «?» no
	// rising pitch: a bare yes/no question is heard as one 25% of the time,
	// with «, да?» 90%.
	confirmQuestionRe = regexp.MustCompile(`^(?:То есть|Получается|Значит|Так значит|Выходит|Так что|Иначе говоря)(?:[^\p{L}\p{N}_?][^?]*)?\?$`)
)

// minTrimmedRunes keeps a trim from leaving a turn shorter than the TTS
// handles reliably (97% correct from 12 characters up).
const minTrimmedRunes = 12

// trimOpeners drops a leading agreement sentence and a leading filler.
func trimOpeners(text string) (string, bool) {
	out := text
	if loc := agreeSentenceRe.FindStringIndex(out); loc != nil && loc[1] < len(out) {
		out = out[loc[1]:]
	}
	if loc := fillerStartRe.FindStringIndex(out); loc != nil && loc[1] < len(out) {
		out = out[loc[1]:]
	}
	if out == text || utf8.RuneCountInString(out) < minTrimmedRunes {
		return text, false
	}
	return upperFirstRune(out), true
}

// markConfirmation turns «То есть X?» into «То есть X, да?». It fires at most
// once per turn and never in a turn that already has «да?»: the tag was
// already overused (5–12 per episode) and a second one in the same breath
// sounds like a tic.
func markConfirmation(text string) (string, bool) {
	if strings.Contains(text, "да?") {
		return text, false
	}
	sents := Sentences(text)
	for i, s := range sents {
		if confirmQuestionRe.MatchString(s) && !ynMarkRe.MatchString(s) {
			sents[i] = strings.TrimRight(strings.TrimSuffix(s, "?"), " ,") + ", да?"
			return strings.Join(sents, " "), true
		}
	}
	return text, false
}

// stripHostLabel removes a leading "Имя:" when the name is one of the hosts or
// A/B — labels are read aloud (5 of 6 clips). Other "Word:" openings are
// content («Возражение: запрещать нужно…») and stay.
func stripHostLabel(text string, names [2]string) string {
	for i := 0; i < 3; i++ {
		t := strings.TrimSpace(text)
		colon := strings.IndexAny(t, ":：")
		if colon <= 0 || colon > 64 {
			return t
		}
		if _, ok := speakerOf(t[:colon], names); !ok {
			return t
		}
		_, size := utf8.DecodeRuneInString(t[colon:])
		text = t[colon+size:]
	}
	return strings.TrimSpace(text)
}

// normQuote is the r4 quote normalization: lowercase, ё→е, collapsed spaces,
// edge punctuation trimmed.
func normQuote(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "ё", "е")
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, " .,!?…«»\"'")
}

var quoteWordRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// quoteInText is the judge's structural check: the flagged quote must be in
// the line (after normalization), or at least 60% of its words longer than
// two letters must be. Judges quote loosely; a flag whose quote is nowhere in
// the line points at nothing a rewrite could fix. A quote with no word longer
// than two letters («с», «и») is no quote at all: as a substring it would
// match — and the sentence-drop fallback would delete — almost any sentence.
func quoteInText(quote, text string) bool {
	q, t := normQuote(quote), normQuote(text)
	var qw []string
	for _, w := range quoteWordRe.FindAllString(q, -1) {
		if utf8.RuneCountInString(w) > 2 {
			qw = append(qw, w)
		}
	}
	if len(qw) == 0 {
		return false
	}
	if strings.Contains(t, q) {
		return true
	}
	tw := map[string]bool{}
	for _, w := range quoteWordRe.FindAllString(t, -1) {
		tw[w] = true
	}
	hit := 0
	for _, w := range qw {
		if tw[w] {
			hit++
		}
	}
	return float64(hit)/float64(len(qw)) >= 0.6
}

// dropSentenceWith removes the sentence(s) carrying quote. ok is false when no
// sentence matches. empty reports that nothing would be left — the whole turn
// is the unsupported claim.
func dropSentenceWith(text, quote string) (out string, ok, empty bool) {
	sents := Sentences(text)
	q := normQuote(quote)
	if r := []rune(q); len(r) > 40 {
		q = string(r[:40])
	}
	if q == "" || !quoteInText(quote, text) {
		return text, false, false
	}
	var keep []string
	for _, s := range sents {
		if !strings.Contains(strings.ReplaceAll(strings.ToLower(s), "ё", "е"), q) {
			keep = append(keep, s)
		}
	}
	if len(keep) == len(sents) {
		// The judge quoted loosely: fall back to the same fuzzy match the
		// structural filter accepted the flag with.
		keep = keep[:0]
		for _, s := range sents {
			if !quoteInText(quote, s) {
				keep = append(keep, s)
			}
		}
	}
	switch {
	case len(keep) == len(sents):
		return text, false, false
	case len(keep) == 0:
		return "", true, true
	}
	return strings.Join(keep, " "), true, false
}

// signoffTurns is how far back from the end of the episode the goodbye
// rules reach: the closing prompt asks for a sign-off of two or three turns.
// The turns before it say what to watch next, and a date there («решение
// ждут на следующей неделе») is a sourced fact that must stay.
const signoffTurns = 3

var (
	// signoffCadenceRe is a goodbye that names when the next episode comes:
	// the writer invented «до встречи через неделю» for a twice-a-day show.
	signoffCadenceRe = regexp.MustCompile(`(?i)(?:до встречи|увидимся|услышимся)\s+(?:через неделю|на следующей неделе|через пару дней|через день|завтра утром|завтра вечером|завтра|сегодня вечером|вечером|утром)|до (?:завтрашнего утра|завтрашнего вечера|следующей недели|завтра|вечера|утра)`)
	// goodbyeMarkRe makes a sentence a goodbye, so a «до завтра» in it is a
	// farewell and not a deadline («блок обещали снять до завтра»).
	goodbyeMarkRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:пока|до встречи|до свидания|спасибо|всего доброго|всего хорошего|счастливо|увидимся|услышимся)(?:[^\p{L}]|$)`)
	// A farewell ends its sentence, at most with the other host's name after
	// it («До завтра, Олег.»).
	farewellTailRe = regexp.MustCompile(`^(?:,\s*\p{L}+)?[\s.!…»"]*$`)
	// bareGoodbyeRe is a two-word goodbye («Пока, Олег.»): too short for the
	// synthesizer, and the fixer padded exactly these with an invented plan
	// («Пока, Марина, до встречи через неделю.»).
	bareGoodbyeRe = regexp.MustCompile(`^(?i:(пока|спасибо|счастливо|всем пока))(?:[,!]?\s+(\p{L}+))?\s*([.!]?)$`)
)

// fixSignoffCadence replaces a goodbye that names another time for the next
// episode with farewell, in the sentences of text that are goodbyes. It
// returns how many it replaced.
func fixSignoffCadence(text, farewell string) (string, int) {
	if farewell == "" {
		return text, 0
	}
	sents := Sentences(text)
	n := 0
	for i, s := range sents {
		out, k := replaceCadence(s, farewell)
		sents[i] = out
		n += k
	}
	if n == 0 {
		return text, 0
	}
	return strings.Join(sents, " "), n
}

func replaceCadence(sent, farewell string) (string, int) {
	var b strings.Builder
	n, last := 0, 0
	for _, loc := range signoffCadenceRe.FindAllStringIndex(sent, -1) {
		start, end := loc[0], loc[1]
		before, _ := utf8.DecodeLastRuneInString(sent[:start])
		after, _ := utf8.DecodeRuneInString(sent[end:])
		// RE2's \b is ASCII-only: «до завтрашнего» must not match «до завтра».
		if (start > 0 && unicode.IsLetter(before)) || (end < len(sent) && unicode.IsLetter(after)) {
			continue
		}
		// A farewell starts the sentence or follows a comma or «и», and ends
		// it: «…, и до встречи через неделю.», «Пока, Марина, до завтра.».
		lead := strings.TrimRight(sent[:start], " «\"")
		atStart := lead == ""
		afterJoin := strings.HasSuffix(lead, ",") || lead == "и" || strings.HasSuffix(lead, " и")
		if !(atStart || afterJoin && goodbyeMarkRe.MatchString(sent)) || !farewellTailRe.MatchString(sent[end:]) {
			continue
		}
		if strings.EqualFold(sent[start:end], farewell) {
			continue
		}
		rep := farewell
		if atStart {
			rep = upperFirstRune(rep)
		}
		b.WriteString(sent[last:start])
		b.WriteString(rep)
		last = end
		n++
	}
	if n == 0 {
		return sent, 0
	}
	b.WriteString(sent[last:])
	return b.String(), n
}

var (
	// listenerThanksRe is the thanks to the listeners, as the sign-off says
	// it: «спасибо, что слушали», «…слушали нас», «…слушали нас сегодня».
	listenerThanksRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(спасибо,?\s+что\s+слушали(?:\s+нас)?(?:\s+сегодня)?)(?:[^\p{L}]|$)`)
	// thanksJoinRe is what joins the thanks to the rest of its sentence.
	thanksJoinRe = regexp.MustCompile(`^\s*[,—–-]?\s*(?:и\s+)?`)
)

// dropListenerThanks removes the thanks to the listeners from a goodbye turn
// and what joins it to the rest («, и »), capitalising what then starts the
// sentence: «Спасибо, что слушали, и до следующего выпуска, Марина.» →
// «До следующего выпуска, Марина.». ok is false when there is no thanks, or
// when what is left would be too short for the synthesizer (the turn is
// then kept as it is).
func dropListenerThanks(text string) (string, bool) {
	m := listenerThanksRe.FindStringSubmatchIndex(text)
	if m == nil {
		return text, false
	}
	start, end := m[2], m[3]
	before := text[:start]
	after := thanksJoinRe.ReplaceAllString(text[end:], "")
	lead := strings.TrimRight(before, " ")
	if lead == "" || strings.ContainsAny(lead[len(lead)-1:], ".!?…") {
		after = upperFirstRune(after)
	} else if strings.HasSuffix(lead, ",") && strings.HasPrefix(strings.TrimLeft(after, " "), ".") {
		before = strings.TrimSuffix(lead, ",") // «…на сайте, спасибо, что слушали.» → «…на сайте.»
	}
	out := strings.Join(strings.Fields(before+after), " ")
	out = strings.NewReplacer(" .", ".", " ,", ",", ",.", ".", ", .", ".").Replace(out)
	if out == "" || slices.Contains(hardViolations(out), gateTooShort) {
		return text, false
	}
	return out, true
}

// extendBareGoodbye turns a goodbye too short for the synthesizer into a
// full one with the episode's farewell, so it never reaches the fixer:
// «Пока, Олег.» → «Пока, Олег, до вечера.». Longer goodbyes («До встречи,
// Олег.») already pass the gate and are left alone: extending them would say
// goodbye twice.
func extendBareGoodbye(text string, names [2]string, farewell string) (string, bool) {
	if farewell == "" || !slices.Contains(hardViolations(text), gateTooShort) {
		return text, false
	}
	m := bareGoodbyeRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return text, false
	}
	punct := "."
	if m[3] == "!" {
		punct = "!"
	}
	if m[2] == "" {
		return m[1] + ", " + farewell + punct, true
	}
	if !strings.EqualFold(m[2], names[0]) && !strings.EqualFold(m[2], names[1]) {
		return text, false
	}
	return m[1] + ", " + m[2] + ", " + farewell + punct, true
}

// A host speaks of herself or himself in the wrong gender now and then
// («Марина: Согласен, если выпустят…» in the implementation run, 3 of 60
// research scripts); the prompts name A as a woman, and this catches what
// slips through. Only forms that cannot be about someone else are touched: a
// turn-initial agreement word, and a short-form adjective or past-tense verb
// right after «я».
var (
	genderLeadRe = regexp.MustCompile(`^(Согласен|Согласна)([,.!:;\s—–-]|$)`)
	genderSelfRe = regexp.MustCompile(`(?i)(^|[^\p{L}])(я\s+(?:(?:не|тоже|вполне|полностью|совсем|очень|уже|бы|так)\s+)?)(согласен|согласна|согласился|согласилась|понял|поняла|думал|думала|ошибся|ошиблась|уверен|уверена|рад|рада|готов|готова|удивл[её]н|удивлена)([^\p{L}]|$)`)
)

// genderForms maps each first-person form to its [feminine, masculine] pair.
var genderForms = func() map[string][2]string {
	m := map[string][2]string{}
	for _, p := range [][2]string{
		{"согласна", "согласен"}, {"согласилась", "согласился"}, {"поняла", "понял"}, {"думала", "думал"},
		{"ошиблась", "ошибся"}, {"уверена", "уверен"}, {"рада", "рад"}, {"готова", "готов"},
		{"удивлена", "удивлён"},
	} {
		m[p[0]], m[p[1]] = p, p
	}
	m["удивлен"] = [2]string{"удивлена", "удивлен"}
	return m
}()

// fixHostGender puts host's self-references in her or his gender: host 0 (A)
// is a woman, host 1 (B) a man.
func fixHostGender(text string, host int) (string, bool) {
	if host != 0 && host != 1 {
		return text, false
	}
	out := text
	if m := genderLeadRe.FindStringSubmatchIndex(out); m != nil {
		rest := out[m[3]:]
		// «Согласен ли ты…» asks the other host: it is about him or her.
		if !strings.HasPrefix(strings.TrimLeft(rest, " "), "ли ") {
			word := [2]string{"Согласна", "Согласен"}[host]
			out = word + out[m[3]:]
		}
	}
	out = genderSelfRe.ReplaceAllStringFunc(out, func(s string) string {
		sm := genderSelfRe.FindStringSubmatch(s)
		forms, ok := genderForms[strings.ToLower(sm[3])]
		if !ok {
			return s
		}
		word := forms[host]
		if r, _ := utf8.DecodeRuneInString(sm[3]); unicode.IsUpper(r) {
			word = upperFirstRune(word)
		}
		return sm[1] + sm[2] + word + sm[4]
	})
	return out, out != text
}
