package podcast

import (
	"os"
	"strings"
	"testing"
)

// testdata/digest_2026-09-29-2.md is the stored article of the real
// 2026-09-29-2 digest (read-only copy from the production database).
func scriptRealArticle(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/digest_2026-09-29-2.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSplitArticleReal(t *testing.T) {
	p := splitArticle(scriptRealArticle(t))
	if !strings.HasPrefix(p.Intro, "Сегодняшний день начинается") || !strings.Contains(p.Intro, "разбираться с последствиями.") {
		t.Errorf("intro = %.120q…", p.Intro)
	}
	if strings.Contains(p.Intro, "##") {
		t.Error("intro contains a heading")
	}
	wantHeadings := []string{
		"DevDay по-новому: дешёвая Sol, обесцененный Pro и агенты, которые не спят",
		"Когда разрешения не работают: Muse, DraftKings и камеры, которые никого не нашли",
		"Платформы ломаются и переезжают: конец ChromeOS, битый macOS и суверенный NixOS",
	}
	if len(p.Sections) != len(wantHeadings) {
		t.Fatalf("sections = %d, want %d", len(p.Sections), len(wantHeadings))
	}
	for i, h := range wantHeadings {
		if p.Sections[i].Heading != h {
			t.Errorf("heading %d = %q, want %q", i, p.Sections[i].Heading, h)
		}
		if len([]rune(p.Sections[i].Body)) < 1000 || strings.HasPrefix(p.Sections[i].Body, "##") {
			t.Errorf("section %d body looks wrong: %.80q", i, p.Sections[i].Body)
		}
	}
	if !strings.HasPrefix(p.Sections[0].Body, "Когда OpenAI вчера открыла подписку Pro") {
		t.Errorf("section 1 starts %.60q", p.Sections[0].Body)
	}
	if !strings.HasSuffix(p.Sections[2].Body, "обещаниями миграций, которые никто не опубликовал.") {
		t.Errorf("section 3 ends %q", p.Sections[2].Body[len(p.Sections[2].Body)-80:])
	}
	if !strings.HasPrefix(p.Outro, "В ближайшие недели ключевым станет") || strings.Contains(p.Outro, "Что это значит") {
		t.Errorf("outro = %.80q", p.Outro)
	}
}

func TestSplitArticleShapes(t *testing.T) {
	p := splitArticle("Вступление.\r\n\r\n## Первая\r\nТекст один.\r\n### Подзаголовок\r\nЕщё текст.\r\n\r\n## Вторая\r\nТекст два.")
	if p.Intro != "Вступление." || len(p.Sections) != 2 || p.Outro != "" {
		t.Fatalf("got %#v", p)
	}
	if p.Sections[0].Body != "Текст один.\n### Подзаголовок\nЕщё текст." {
		t.Errorf("sub-heading must stay in its section: %q", p.Sections[0].Body)
	}

	p = splitArticle("## Что это значит для рынка\nСередина.\n\n## Итог\nКонец.")
	if p.Intro != "" || len(p.Sections) != 2 || p.Outro != "" {
		t.Errorf("an outro-like heading that is not last is a topic: %#v", p)
	}

	p = splitArticle("Только текст без разделов.")
	if p.Intro != "Только текст без разделов." || len(p.Sections) != 0 {
		t.Errorf("no sections: %#v", p)
	}
}
