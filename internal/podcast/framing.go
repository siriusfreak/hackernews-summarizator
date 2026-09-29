package podcast

import (
	"time"
)

// Framing holds the wording that depends on what kind of episode this is, in
// one place: phase 2 adds single-story deep dives that need their own label
// and sign-off, and the pipeline must switch them without touching the
// prompts' measured rules.
type Framing struct {
	// MorningLabel and EveningLabel name the episode; the date in words is
	// appended («вечерний выпуск, двадцать девятое сентября»). The label is
	// computed here, not by the model, so it cannot drift from the real date.
	MorningLabel string
	EveningLabel string
	// SignoffNote is what one host says in the sign-off.
	SignoffNote string
	// MissingOutro stands in for the outro text when the article has no
	// "Что это значит…" block, so the closing still has a SOURCE to lean on.
	MissingOutro string
	// OutlineNote follows the numbered topic list: the headings are written
	// for the eye and may carry Latin and digits.
	OutlineNote string
}

// DailyFraming is the twice-a-day review.
var DailyFraming = Framing{
	MorningLabel: "утренний выпуск",
	EveningLabel: "вечерний выпуск",
	SignoffNote:  "текст выпуска со ссылками на все источники есть на сайте и в нашем телеграм-канале",
	MissingOutro: "(в обзоре нет отдельного заключения)",
	OutlineNote:  "(These headings are from the written review: never read them out verbatim, say the topic in your own words.)",
}

// morningBefore is the hour (in the digest's time zone) before which an
// episode is the morning one.
const morningBefore = 12

// EpisodeLabel names the episode published at at, in loc (nil = UTC).
func (f Framing) EpisodeLabel(at time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	at = at.In(loc)
	part := f.EveningLabel
	if at.Hour() < morningBefore {
		part = f.MorningLabel
	}
	return part + ", " + DateInWords(at)
}

// ordinalDays are the neuter nominative ordinals used for a date
// («двадцать девятое»). Digits are read correctly 37% of the time and never in
// the right case, so the date is spelled out in Go, not left to the model.
var ordinalDays = [31]string{
	"первое", "второе", "третье", "четвёртое", "пятое", "шестое", "седьмое", "восьмое", "девятое", "десятое",
	"одиннадцатое", "двенадцатое", "тринадцатое", "четырнадцатое", "пятнадцатое", "шестнадцатое", "семнадцатое",
	"восемнадцатое", "девятнадцатое", "двадцатое", "двадцать первое", "двадцать второе", "двадцать третье",
	"двадцать четвёртое", "двадцать пятое", "двадцать шестое", "двадцать седьмое", "двадцать восьмое",
	"двадцать девятое", "тридцатое", "тридцать первое",
}

// genitiveMonths follow a day ordinal («двадцать девятое сентября»).
var genitiveMonths = [12]string{
	"января", "февраля", "марта", "апреля", "мая", "июня",
	"июля", "августа", "сентября", "октября", "ноября", "декабря",
}

// DateInWords spells the calendar day of t as spoken Russian:
// "двадцать девятое сентября". It uses t's own location.
func DateInWords(t time.Time) string {
	return ordinalDays[t.Day()-1] + " " + genitiveMonths[t.Month()-1]
}
