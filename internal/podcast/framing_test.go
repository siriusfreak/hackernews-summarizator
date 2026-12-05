package podcast

import (
	"testing"
	"time"
)

func TestDateInWordsAllDaysAndMonths(t *testing.T) {
	days := []string{
		"первое", "второе", "третье", "четвёртое", "пятое", "шестое", "седьмое", "восьмое", "девятое", "десятое",
		"одиннадцатое", "двенадцатое", "тринадцатое", "четырнадцатое", "пятнадцатое", "шестнадцатое",
		"семнадцатое", "восемнадцатое", "девятнадцатое", "двадцатое", "двадцать первое", "двадцать второе",
		"двадцать третье", "двадцать четвёртое", "двадцать пятое", "двадцать шестое", "двадцать седьмое",
		"двадцать восьмое", "двадцать девятое", "тридцатое", "тридцать первое",
	}
	months := []string{"января", "февраля", "марта", "апреля", "мая", "июня", "июля", "августа",
		"сентября", "октября", "ноября", "декабря"}

	// Every day of a leap year exercises all 31 days and all 12 months.
	for d := time.Date(2028, 1, 1, 12, 0, 0, 0, time.UTC); d.Year() == 2028; d = d.AddDate(0, 0, 1) {
		want := days[d.Day()-1] + " " + months[d.Month()-1]
		if got := DateInWords(d); got != want {
			t.Fatalf("DateInWords(%s) = %q, want %q", d.Format("2006-01-02"), got, want)
		}
		if v := hardViolations("Сегодня " + DateInWords(d) + "."); len(v) > 0 {
			t.Fatalf("%s fails speech gates: %v", d.Format("2006-01-02"), v)
		}
	}
}

func TestEpisodeLabel(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	cases := []struct {
		at   time.Time
		want string
	}{
		// The real 2026-09-29-2 digest: 18:08 UTC = 20:08 in Berlin.
		{time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC), "вечерний выпуск, двадцать девятое сентября"},
		{time.Date(2026, 9, 29, 6, 0, 0, 0, time.UTC), "утренний выпуск, двадцать девятое сентября"},
		// 09:59 UTC is 11:59 in Berlin (summer): still morning; 10:00 UTC is noon.
		{time.Date(2026, 9, 29, 9, 59, 0, 0, time.UTC), "утренний выпуск, двадцать девятое сентября"},
		{time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC), "вечерний выпуск, двадцать девятое сентября"},
		// 23:30 UTC on the 31st of December is already the 1st of January in Berlin.
		{time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC), "утренний выпуск, первое января"},
	}
	for _, tc := range cases {
		if got := DailyFraming.EpisodeLabel(tc.at, berlin); got != tc.want {
			t.Errorf("EpisodeLabel(%s) = %q, want %q", tc.at, got, tc.want)
		}
	}
	if got := DailyFraming.EpisodeLabel(time.Date(2026, 3, 8, 11, 0, 0, 0, time.UTC), nil); got != "утренний выпуск, восьмое марта" {
		t.Errorf("nil location: %q", got)
	}
}

func TestWriterEpisodeLabelDefaultsToBerlin(t *testing.T) {
	if _, err := time.LoadLocation("Europe/Berlin"); err != nil {
		t.Skip("no tzdata:", err)
	}
	w := NewWriter(nil, nil, scriptTestShow, "Russian", scriptTestLogger())
	d := scriptTestDigest()
	d.PublishedAt = time.Date(2026, 9, 29, 10, 30, 0, 0, time.UTC) // 12:30 in Berlin
	if got := w.EpisodeLabel(d); got != "вечерний выпуск, двадцать девятое сентября" {
		t.Errorf("got %q", got)
	}
	w = NewWriter(nil, nil, scriptTestShow, "Russian", scriptTestLogger(), WithLocation(time.UTC))
	if got := w.EpisodeLabel(d); got != "утренний выпуск, двадцать девятое сентября" {
		t.Errorf("UTC: got %q", got)
	}
}

func TestFarewellFollowsTheSchedule(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	// DIGEST_AT 06:00 and 20:00 in Berlin.
	morning := time.Date(2026, 9, 29, 4, 5, 0, 0, time.UTC)
	evening := time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC)
	if got := DailyFraming.Farewell(morning, berlin); got != "до вечера" {
		t.Errorf("morning: %q", got)
	}
	if got := DailyFraming.Farewell(evening, berlin); got != "до завтрашнего утра" {
		t.Errorf("evening: %q", got)
	}
	if got := (Framing{}).Farewell(evening, berlin); got != neutralFarewell {
		t.Errorf("no farewell set: %q", got)
	}
	for _, f := range []string{DailyFraming.MorningFarewell, DailyFraming.EveningFarewell, neutralFarewell} {
		if v := hardViolations("Пока, Олег, " + f + "."); len(v) > 0 {
			t.Errorf("%q fails %v", f, v)
		}
		if got, _ := fixSignoffCadence("Спасибо, что слушали, и "+f+".", f); got != "Спасибо, что слушали, и "+f+"." {
			t.Errorf("the farewell itself was rewritten: %q", got)
		}
	}
}
