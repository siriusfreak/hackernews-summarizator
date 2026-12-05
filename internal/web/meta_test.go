package web

import (
	"strings"
	"testing"
	"time"
)

// The "Ссылки по теме" section lists bare URLs. Telegram auto-links them in a
// post; a web page must do it itself or they are dead text.
func TestLinkifyMakesBareURLsClickable(t *testing.T) {
	got := linkify("Unit 42: разбор — https://unit42.paloaltonetworks.com/npm, читайте.")

	if !strings.Contains(got, `<a href="https://unit42.paloaltonetworks.com/npm">`) {
		t.Errorf("URL not linked: %s", got)
	}
	// The comma after the URL belongs to the sentence, not to the address.
	if strings.Contains(got, `paloaltonetworks.com/npm,"`) {
		t.Errorf("trailing punctuation swallowed into href: %s", got)
	}
	if !strings.Contains(got, ", читайте.") {
		t.Errorf("text after the URL was lost: %s", got)
	}
}

func TestLinkifyEscapesSurroundingText(t *testing.T) {
	got := linkify(`a <script>alert(1)</script> b https://example.com/x`)

	if strings.Contains(got, "<script>") {
		t.Errorf("markup was not escaped: %s", got)
	}
	if !strings.Contains(got, `<a href="https://example.com/x">`) {
		t.Errorf("URL not linked: %s", got)
	}
}

func TestRenderBodyAcceptsStarBullets(t *testing.T) {
	text := "Вступление.\n\n* Первый пункт\n* Второй пункт со ссылкой: https://example.com/a\n\nКонец."

	got := renderBody("Заголовок", time.Time{}, text, nil)

	if n := strings.Count(got, "<li>"); n != 2 {
		t.Errorf("expected 2 list items from '*' bullets, got %d: %s", n, got)
	}
	if strings.Count(got, "<ul>") != 1 {
		t.Errorf("bullets must form one list: %s", got)
	}
	if !strings.Contains(got, `<a href="https://example.com/a">`) {
		t.Errorf("URL inside a bullet not linked: %s", got)
	}
}

func TestRenderBodyKeepsHeadingsAndParagraphs(t *testing.T) {
	got := renderBody("T", time.Time{}, "Абзац.\n\n## Секция\n\nЕщё абзац.", nil)

	for _, want := range []string{"<h1>T</h1>", "<h2>Секция</h2>", "<p>Абзац.</p>", "<p>Ещё абзац.</p>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}
