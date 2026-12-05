package podcast

import (
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"hackernews-summarizator/internal/domain"
)

// Framing holds the wording that depends on what kind of episode this is, in
// one place: the daily review and the single-story deep dive (Digest.Kind)
// differ in label, opening, sign-off and caption, and the pipeline switches
// them without touching the prompts' measured rules.
type Framing struct {
	// Label, when set, names every episode of the framing as is, with no
	// part of the day and no date: a deep dive is not part of the schedule,
	// and the story it takes apart may be days old.
	Label string
	// MorningLabel and EveningLabel name the episode when Label is empty;
	// the date in words is appended («вечерний выпуск, двадцать девятое
	// сентября»). The label is computed here, not by the model, so it cannot
	// drift from the real date.
	MorningLabel string
	EveningLabel string
	// OpeningSetup is step 2 of the opening prompt: what the episode is
	// about and how the hosts announce it (prompts/opening_*.txt). Empty
	// means the daily one.
	OpeningSetup string
	// SignoffNote is what one host says in the sign-off.
	SignoffNote string
	// MorningFarewell and EveningFarewell are how the hosts say goodbye: they
	// name when the next episode comes, which the model cannot know. Left to
	// itself it invented a cadence («до встречи через неделю» on the real
	// 2026-09-29-2 episode, «до завтра» on a morning one), and the judge never
	// checks a sign-off. Empty means neutralFarewell, for a framing without a
	// schedule (a one-off deep dive).
	MorningFarewell string
	EveningFarewell string
	// MissingOutro stands in for the outro text when the article has no
	// "Что это значит…" block, so the closing still has a SOURCE to lean on.
	MissingOutro string
	// OutlineNote follows the numbered topic list: the headings are written
	// for the eye and may carry Latin and digits.
	OutlineNote string
	// CaptionTalk and CaptionLink word the Telegram caption: «{hosts}
	// обсуждают выпуск, N мин.» and the link to the text («Текст выпуска →»).
	CaptionTalk string
	CaptionLink string
}

// DailyFraming is the twice-a-day review (DIGEST_AT 06:00 and 20:00): after
// the morning episode comes the evening one, after the evening one the next
// morning's.
var DailyFraming = Framing{
	MorningLabel:    "утренний выпуск",
	EveningLabel:    "вечерний выпуск",
	OpeningSetup:    scriptPrompts.openingDaily,
	SignoffNote:     "текст выпуска со ссылками на все источники есть на сайте и в нашем телеграм-канале",
	MorningFarewell: "до вечера",
	EveningFarewell: "до завтрашнего утра",
	MissingOutro:    "(в обзоре нет отдельного заключения)",
	OutlineNote:     "(These headings are from the written review: never read them out verbatim, say the topic in your own words.)",
	CaptionTalk:     "обсуждают выпуск",
	CaptionLink:     "Текст выпуска →",
}

// StoryFraming is the deep dive into one story, made on request at any hour.
// It has no farewell of its own, so the hosts say the neutral «до следующего
// выпуска»: the next episode may be the evening review or another deep dive,
// and naming either would be the invented cadence the farewell exists to
// prevent. The sign-off points to the site only, because a story requested
// there has no post in the channel.
var StoryFraming = Framing{
	Label:        "разбор одной истории",
	OpeningSetup: scriptPrompts.openingStory,
	SignoffNote:  "текст разбора со ссылками на источники есть на сайте",
	MissingOutro: "(в разборе нет отдельного заключения)",
	OutlineNote:  "(These headings are from the written deep dive: never read them out verbatim, say the angle in your own words.)",
	CaptionTalk:  "разбирают историю",
	CaptionLink:  "Текст разбора →",
}

// ReportFraming is the short episode of a feed report (REPORT_AT, four a
// day): a quick roundup by topic. Its sign-off points to the channel post it
// replies to; its goodbye is neutral, as the next episode may be a report,
// the daily review or a deep dive.
var ReportFraming = Framing{
	Label:        "короткая сводка ленты",
	OpeningSetup: scriptPrompts.openingReport,
	SignoffNote:  "весь список с короткими описаниями и ссылками — в посте нашего телеграм-канала, к которому этот выпуск",
	MissingOutro: "(в сводке нет отдельного заключения: попрощайтесь коротко)",
	OutlineNote:  "(These headings are the report's topics: say each in your own words, never read them out verbatim.)",
	CaptionTalk:  "пересказывают сводку",
	CaptionLink:  "Материалы выпуска →",
}

// FramingFor is the framing of an episode made from a digest of kind
// (Digest.Kind): StoryFraming for a deep dive, ReportFraming for a feed
// report, DailyFraming for anything else, an empty kind included (digests
// stored before kinds existed).
func FramingFor(kind string) Framing {
	switch kind {
	case domain.DigestStory:
		return StoryFraming
	case domain.DigestReport:
		return ReportFraming
	}
	return DailyFraming
}

// morningBefore is the hour (in the digest's time zone) before which an
// episode is the morning one.
const morningBefore = 12

// EpisodeLabel names the episode published at at, in loc (nil = UTC).
func (f Framing) EpisodeLabel(at time.Time, loc *time.Location) string {
	if f.Label != "" {
		return f.Label
	}
	at = inZone(at, loc)
	part := f.EveningLabel
	if isMorning(at) {
		part = f.MorningLabel
	}
	return part + ", " + DateInWords(at)
}

// Farewell is the goodbye for the episode published at at, in loc (nil =
// UTC): the morning episode says «до вечера», the evening one «до
// завтрашнего утра».
func (f Framing) Farewell(at time.Time, loc *time.Location) string {
	out := f.EveningFarewell
	if isMorning(inZone(at, loc)) {
		out = f.MorningFarewell
	}
	if out == "" {
		return neutralFarewell
	}
	return out
}

// Caption is the Telegram caption (HTML) of an episode in this framing:
//
//	<b>Подкаст: {title}</b>
//	{host A} и {host B} {CaptionTalk}, {N} мин.
//
//	<a href="{url}">{CaptionLink}</a>
//
// Empty caption words fall back to the daily ones.
func (f Framing) Caption(title, url string, show Show, duration time.Duration) string {
	talk, link := f.CaptionTalk, f.CaptionLink
	if talk == "" {
		talk = DailyFraming.CaptionTalk
	}
	if link == "" {
		link = DailyFraming.CaptionLink
	}
	if utf8.RuneCountInString(title) > maxCaptionTitleRunes {
		title = string([]rune(title)[:maxCaptionTitleRunes]) + "…"
	}
	minutes := max(1, int(math.Round(duration.Minutes())))
	return fmt.Sprintf("<b>Подкаст: %s</b>\n%s и %s %s, %d мин.\n\n<a href=\"%s\">%s</a>",
		htmlEscaper.Replace(title), htmlEscaper.Replace(show.Hosts[0].Name), htmlEscaper.Replace(show.Hosts[1].Name),
		htmlEscaper.Replace(talk), minutes, htmlEscaper.Replace(url), htmlEscaper.Replace(link))
}

// neutralFarewell promises no time: the closing prompt needs some goodbye,
// and an empty one would leave the model to invent a schedule again.
const neutralFarewell = "до следующего выпуска"

func inZone(at time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return at.In(loc)
}

func isMorning(at time.Time) bool { return at.Hour() < morningBefore }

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
