package podcast

import (
	"reflect"
	"strings"
	"testing"
)

func TestHardViolations(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"Это совершенно нормальная реплика ведущей.", nil},
		{"Через API и VPN, на SSD и USB, в HTML, а ещё GPT шесть.", nil},
		{"Модель GPT-шесть вышла вчера вечером.", nil},
		{"Модели GPT-6 Сол и GPT-5.6 вышли вчера.", []string{gateDigit}},
		{"Алгоритм Нео Фейс M40 никого не нашёл.", []string{gateDigit, gateLatin}},
		{"В 2026 году всё изменилось окончательно.", []string{gateDigit}},
		{"Компания OpenAI выпустила новую модель.", []string{gateLatin}},
		{"Выросло на пятьдесят % за один квартал.", []string{gateSymbol}},
		{"Цена выросла на сорок $ за месяц подписки.", []string{gateSymbol}},
		{"Выручка составила восемь млрд долларов.", []string{gateAbbrev}},
		{"Это, т. е. подписка, стала дороже.", []string{gateAbbrev}},
		{"Это случилось в двадцатом г. прошлого века.", []string{gateAbbrev}},
		{"Подробности есть на theverge.com, почитайте.", []string{gateLatin, gateURL}},
		{"Подробности по ссылке https://пример.рф прямо тут.", []string{gateLatin, gateURL}},
		{"Да.", []string{gateTooShort}},
		{"Ну да, конечно", []string{}},
		{"Да, конечно.", []string{gateTooShort}},
		{"Отличная шутка (смеётся), правда смешно.", []string{gateStage}},
		{"Отличная шутка [пауза] правда смешно.", []string{gateStage}},
		{"Музыка в метро играет всё громче.", nil},
		{"Я слышал, что это не так уж и дорого.", []string{gateHearsay}},
		{"У нас на работе такое тоже случалось.", []string{gateHearsay}},
		{"Это слышали все, кто следил за новостями.", nil},
		{"Модель выдала 剔除 посреди русского слова.", []string{gateForeign}},
		// Rewrites the fix pass accepted on the real 2026-09-29-2 digest.
		{"Опен С У З Е и Федора отсеяли из-за привязки к С У З Е.", []string{gateLetters}},
		{"Суверенный стек на Никс О С уже в пилотах.", []string{gateLetters}},
		{"Да, мак О С двадцать семь набита багами.", []string{gateLetters}},
		{"При валовом доходе восемь и семь миллиардов долларов.", []string{gateNumPair}},
		{"Сол теперь стоит два и десять долларов за миллион токенов.", []string{gateNumPair}},
		// Rule 2's own letter names and ordinary Russian stay clean.
		{"Литография И Ю Ви стоит дорого, говорит И Эф Эф.", nil},
		{"В И Эф Эф считают, что этого мало.", nil},
		{"Прошивка Ю И Эф Ай снова ломается.", nil},
		{"Переход с Ай О Эс на Мак О Эс и Ай Би Эм.", nil},
		{"Закрепят двадцать икс как маркетинговый ярлык.", nil},
		{"Это было в двадцать пятом и двадцать шестом годах.", nil},
		{"Восемь и семь десятых миллиарда долларов за год.", nil},
		{"Два доллара и десять долларов за миллион токенов.", nil},
	}
	for _, tc := range cases {
		got := hardViolations(tc.text)
		if len(got) == 0 && len(tc.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("hardViolations(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestSoftViolations(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"Это важно — и дорого.", softDash},
		{"Это важно (и дорого).", softParen},
		{"Это **важно** сказать.", softMarkup},
		{"Это важно 🚀 сказать.", softMarkup},
		{"Он еще не вышел из отпуска.", softNoYo},
		{"Они быстро отреагировали?", softBareYN},
		{strings.Repeat("очень ", 40) + "длинное предложение.", softLongSentence},
		{strings.Repeat("Слово за словом идёт речь. ", 25), softTooLong},
	}
	for _, tc := range cases {
		got := softViolations(tc.text)
		found := false
		for _, v := range got {
			found = found || v == tc.want
		}
		if !found {
			t.Errorf("softViolations(%q) = %v, want it to include %s", tc.text, got, tc.want)
		}
	}
	for _, ok := range []string{
		"Они хоть быстро отреагировали, или нет?",
		"Его всё равно продлили, да?",
		"Почему это случилось так быстро?",
		"Есть ли в этом подвох?",
	} {
		for _, v := range softViolations(ok) {
			if v == softBareYN {
				t.Errorf("%q flagged as a bare yes/no question", ok)
			}
		}
	}
}

func TestGateMessageNamesLatinWords(t *testing.T) {
	msg := gateMessage(gateLatin, "Сравнили Dots, API и DraftKings, а ещё Dots.")
	if !strings.Contains(msg, "(Dots, DraftKings)") || strings.Contains(msg, "%s") {
		t.Errorf("latin message = %q", msg)
	}
	msg = gateMessage(gateLetters, "Алгоритм Нео Фейс М сорок и Опен С У З Е.")
	if !strings.Contains(msg, "(«С У З Е», «Фейс М»)") || strings.Contains(msg, "%s") {
		t.Errorf("letters message = %q", msg)
	}
	for code := range gateMessages {
		if gateMessage(code, "текст") == "" {
			t.Errorf("no message for %s", code)
		}
	}
}

// The spelled-letters gate over every script the project has produced: the
// real e2e episode's accepted rewrites are caught, and nothing else in it is.
func TestSpelledLettersOnTheRealEpisode(t *testing.T) {
	bad := []string{
		"Нидерланды запустили программу Да ВО, суверенный стек на Никс О С.",
		"Опен С У З Е и Федора отсеяли из-за коммерческой привязки к С У З Е и Ай Би Эм.",
		"Это как перейти с Ай О С двадцать шесть на Ай О С двадцать семь.",
	}
	for _, text := range bad {
		if !spelledLetters(text) {
			t.Errorf("not flagged: %q", text)
		}
	}
	for _, text := range []string{
		"Колумнист Инк Джейсон Атен при установке явно отклонил доступ к сообщениям.",
		"Олег, как думаешь, это просто баг или принцип такой?",
		"Защитники Гугл говорят, что формально обещание не сломано.",
		"А под конец Гугл хоронит свою операционную систему.",
		"И вот тут подвох: И Эф Эф говорит, что используются только данные самой платформы.",
	} {
		if spelledLetters(text) {
			t.Errorf("flagged: %q", text)
		}
	}
}
