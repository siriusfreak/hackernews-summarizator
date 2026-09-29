package podcast

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/genai"
)

const realDigestTitle = "DevDay, который съел подписку: OpenAI меняет правила, а агенты — чужие границы"

func TestGlossaryCandidatesOnTheRealArticle(t *testing.T) {
	article, _ := articleBrands.Replace(scriptRealArticle(t))
	title, _ := articleBrands.Replace(realDigestTitle)
	items := glossaryCandidates(title, article)
	t.Logf("%d items: %q", len(items), items)
	if len(items) < 40 || len(items) > maxGlossaryItems {
		t.Errorf("%d items", len(items))
	}
	for _, want := range []string{"Muse", "Googlebook OS", "Sol", "Astra", "Decisions", "DAWO", "Golden Gate", "Sane Bar",
		"Jayden Butts", "NEC NeoFace M40", "Superintelligence Labs", "Business Premium", "Full Disk Access", "Inc"} {
		if !slices.Contains(items, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{
		"OpenAI", "DevDay", "ChromeOS", "NixOS", "openSUSE", "SUSE", "IBM", "HN", // the dictionary has them
		"API", "GPT-5.6", "GPT-6", // allowlisted acronyms and digits only
		"GPT-6 Sol", "Decisions API", "GPT-6 Astra", // they split a name: «Десижнс Ай Пи Ай» in a live run
		"Inc.", "Pro.", // a sentence's full stop is not part of the name
	} {
		if slices.Contains(items, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
	if items[0] != "Pro" || items[1] != "Sol" {
		t.Errorf("items are not in order of appearance: %q", items[:2])
	}
}

func TestGlossaryCandidatesCap(t *testing.T) {
	var b strings.Builder
	for i := range 200 {
		fmt.Fprintf(&b, "Name%c%c и ", 'A'+i%26, 'a'+i/26)
	}
	if n := len(glossaryCandidates(b.String())); n != maxGlossaryItems {
		t.Errorf("%d items", n)
	}
}

func TestParseGlossaryReply(t *testing.T) {
	items := []string{"Muse", "EFF", "GPT-6 Sol", "openSUSE", "NixOS", "DAWO", "SUSE", "Golden Gate", "Full Disk Access",
		"NEC NeoFace M40", "IBM", "Luna", "Sane Bar", "Dots", "AI", "Tahoe", "Victoria", "Citizens Bank", "M40"}
	raw := strings.Join([]string{
		"Вот ответ:",
		"1. Muse|Мьюз",
		"EFF|И Эф Эф",
		"GPT-6 Sol|GPT-6 Сол",
		"openSUSE|Опен С У З Е", // the fix call's letter garbage
		"NixOS|Никс О С",
		"DAWO|Да ВО",
		"SUSE|Сузе",
		"golden gate|«Голден Гейт»", // case and quotes differ from the request
		"Full Disk Access|-",
		"NEC NeoFace M40|Нек Нео Фейс Эм 41", // a digit the item does not have
		"IBM|Ай-Би-Эм",                       // hyphenated letter names
		"Luna|Luna",                          // not transcribed at all
		"Sane Bar|Сейн Bar",                  // half transcribed
		"Dots|Дотс (агенты)",                 // a bracket
		"AI|ИИ",                              // an acronym said as one word
		"Muse|Муза",                          // a second answer for the same item
		"Chrome|Хром",                        // not requested
		"Tahoe|Тахо",
		"Citizens Bank|Ситізенс Банк", // a Ukrainian і (live run)
		"M40|Эм Форти",                // the digits became an English word (live run)
	}, "\n")
	kept, dropped := parseGlossaryReply(raw, items)
	want := []brandEntry{
		{"Muse", "Мьюз"}, {"EFF", "И Эф Эф"}, {"GPT-6 Sol", "GPT-6 Сол"}, {"SUSE", "Сузе"},
		{"Golden Gate", "Голден Гейт"}, {"AI", "ИИ"}, {"Tahoe", "Тахо"},
	}
	if !slices.Equal(kept, want) {
		t.Errorf("kept %v\nwant %v", kept, want)
	}
	for item, reason := range map[string]string{
		"openSUSE": "single letters", "NixOS": "single letters", "DAWO": "capital syllable", "Full Disk Access": "translated",
		"NEC NeoFace M40": "new digits", "IBM": "hyphenated letters", "Luna": "no Cyrillic", "Sane Bar": "Latin left", "Citizens Bank": "non-Russian letters", "M40": "digits lost", "Dots": "punctuation", "Victoria": "not answered",
	} {
		if !strings.HasPrefix(dropped[item], reason) {
			t.Errorf("%s dropped as %q, want %q", item, dropped[item], reason)
		}
	}
	for _, e := range kept {
		if v := hardViolations(e.to + " это название."); len(v) > 0 && !slices.Equal(v, []string{gateDigit}) {
			t.Errorf("%q fails %v", e.to, v)
		}
	}
}

func TestEpisodeNamesNote(t *testing.T) {
	ep := newEpisodeNames([]brandEntry{{"Muse", "Мьюз"}, {"Golden Gate", "Голден Гейт"}})
	got := ep.note("Мьюз от Мета копирует базу, а Гугл молчит. Мьюз снова.")
	if want := "NAMES: the SOURCE spells these names the way the listener must hear them; write them exactly so, declined as usual: Мьюз, Мета, Гугл."; got != want {
		t.Errorf("got %q", got)
	}
	if got := ep.note("Метаданные и гуглить не имена."); got != "" {
		t.Errorf("a name inside a longer word: %q", got)
	}
}

// glossaryArticle has names outside the dictionary in every part.
const glossaryArticle = `Сегодня про агента Muse и конец ChromeOS.

## Агент Muse
Muse от Meta скопировал базу Messages без разрешения, 187 462 строки.

## Конец ChromeOS
Google хоронит ChromeOS ради Googlebook OS. В Нидерландах запустили DAWO.

## Что это значит дальше
Ждём ответа Meta по Muse и списка моделей для Googlebook OS.`

type glossaryScenario struct {
	glossaryErr error
	glossary    string
}

func (g *glossaryScenario) writer(prompt string) (string, genai.FinishReason, error) {
	stop := genai.FinishReasonStop
	switch {
	case strings.HasPrefix(prompt, "A Russian speech synthesizer that cannot read Latin"):
		return g.glossary, stop, g.glossaryErr
	case strings.Contains(prompt, "YOUR PART: the opening"):
		return fakeOpening, stop, nil
	case strings.Contains(prompt, "topic 1 of 2"):
		// The writer copies a Latin name from memory, and a digit.
		return `A: Начнём с агента. Muse от Мета скопировал базу сообщений без разрешения.
B: И сколько там было строк, известно?
A: Сто восемьдесят семь тысяч строк, это вся переписка.
B: Звучит как полный провал с разрешениями.
A: Да, и компания пока ничего не объяснила.
B: Тогда вопросов к ним только больше, честно говоря.
A: В 2026 году такого быть не должно, но оно есть.
B: Посмотрим, что они скажут дальше.`, stop, nil
	case strings.Contains(prompt, "topic 2 of 2"):
		return fakeSection2, stop, nil
	case strings.Contains(prompt, "YOUR PART: the closing"):
		return fakeClosing, stop, nil
	case strings.HasPrefix(prompt, "Below is part of the script"):
		block := prompt[strings.Index(prompt, "LINES TO REWRITE:"):]
		var out []string
		for _, m := range problemLineRe.FindAllStringSubmatch(block, -1) {
			if strings.Contains(m[2], "contains digits") {
				out = append(out, m[1]+"|В две тысячи двадцать шестом году такого быть не должно, но оно есть.")
			}
		}
		return strings.Join(out, "\n"), stop, nil
	}
	return "", "", fmt.Errorf("unexpected writer prompt: %.80q", prompt)
}

func TestWriteUsesOneGlossaryForTheWholeEpisode(t *testing.T) {
	g := &glossaryScenario{glossary: "Muse|Мьюз\nMessages|-\nGooglebook OS|Гуглбук О Эс\nDAWO|Да ВО"}
	writer := &scriptFakeLLM{name: "writer", reply: g.writer}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	d := scriptTestDigest()
	d.Article = glossaryArticle
	script, st, err := w.WriteWithStats(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if st.GlossaryItems != 4 || st.GlossaryKept != 2 {
		t.Errorf("glossary items %d, kept %d", st.GlossaryItems, st.GlossaryKept)
	}
	gp := writer.promptsContaining("ITEMS:")
	if len(gp) != 1 || !strings.HasSuffix(strings.TrimSpace(gp[0]), "ITEMS:\nMuse\nMessages\nGooglebook OS\nDAWO") {
		t.Fatalf("glossary prompts = %d: %q", len(gp), gp)
	}

	// Every writer prompt shows the same spelling and never the Latin one.
	for _, part := range []string{"YOUR PART: the opening", "topic 1 of 2", "topic 2 of 2", "YOUR PART: the closing"} {
		p := writer.promptsContaining(part)[0]
		if strings.Contains(p, "Muse") || strings.Contains(p, "Googlebook") {
			t.Errorf("%s prompt still has the Latin name", part)
		}
		if !strings.Contains(p, "Мьюз") {
			t.Errorf("%s prompt lacks «Мьюз»", part)
		}
	}
	sec2 := writer.promptsContaining("topic 2 of 2")[0]
	if !strings.Contains(sec2, "declined as usual: Хром О Эс, Гугл, Гуглбук О Эс.") || strings.Contains(sec2, "declined as usual: Мьюз") {
		t.Error("section 2 NAMES must list its own names only")
	}
	if !strings.Contains(sec2, "запустили DAWO") {
		t.Error("a dropped glossary entry must leave the name as the source has it")
	}
	// The fixer's SOURCE carries the glossary too.
	fix := writer.promptsContaining("LINES TO REWRITE:")
	if len(fix) != 1 || !strings.Contains(fix[0], "Мьюз от Мета скопировал базу Messages") {
		t.Errorf("fix prompts = %d, or the SOURCE lacks the glossary", len(fix))
	}
	// The Latin name the writer copied was transcribed for free: no fix call
	// was spent on it, and the script says it the same way.
	text := script.String()
	if !strings.Contains(text, "Начнём с агента. Мьюз от Мета скопировал") || strings.Contains(text, "Muse") {
		t.Errorf("script:\n%s", text)
	}
	if st.GateTurns != 1 || st.FixApplied != 1 || st.ResidualHard != 0 {
		t.Errorf("stats %+v", st)
	}
}

func TestWriteWithoutAGlossaryWhenTheCallFails(t *testing.T) {
	g := &glossaryScenario{glossaryErr: errors.New("provider down")}
	writer := &scriptFakeLLM{name: "writer", reply: g.writer}
	w := NewWriter(writer, nil, scriptTestShow, "Russian", scriptTestLogger())
	d := scriptTestDigest()
	d.Article = glossaryArticle
	script, st, err := w.WriteWithStats(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if st.GlossaryItems != 4 || st.GlossaryKept != 0 || script.NumTurns() == 0 {
		t.Errorf("stats %+v", st)
	}
	if p := writer.promptsContaining("topic 1 of 2")[0]; !strings.Contains(p, "Muse от Мета") {
		t.Error("without a glossary the section keeps the source's Latin name")
	}
}
