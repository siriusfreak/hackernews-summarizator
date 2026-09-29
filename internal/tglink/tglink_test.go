package tglink

import (
	"net/url"
	"strings"
	"testing"
)

func TestInstantViewWrapsAndEncodes(t *testing.T) {
	got := InstantView("https://digest.siriusfrk.ru/stories/hackernews/49166984", "a273a344f8e462")

	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("result is not a URL: %v", err)
	}
	if u.Host != "t.me" || u.Path != "/iv" {
		t.Errorf("want t.me/iv, got %s%s", u.Host, u.Path)
	}
	// The page URL must survive as a single parameter — an unescaped one would
	// let its own query string swallow rhash.
	if q := u.Query().Get("url"); q != "https://digest.siriusfrk.ru/stories/hackernews/49166984" {
		t.Errorf("url param = %q", q)
	}
	if q := u.Query().Get("rhash"); q != "a273a344f8e462" {
		t.Errorf("rhash param = %q", q)
	}
}

func TestInstantViewSurvivesQueryInPageURL(t *testing.T) {
	got := InstantView("https://example.com/a?b=1&c=2", "hash")

	u, _ := url.Parse(got)
	if q := u.Query().Get("url"); q != "https://example.com/a?b=1&c=2" {
		t.Errorf("page query was mangled: %q", q)
	}
	if q := u.Query().Get("rhash"); q != "hash" {
		t.Errorf("rhash lost: %q", q)
	}
}

// Without a template the posts must still carry a working link.
func TestInstantViewWithoutRHashReturnsPlainURL(t *testing.T) {
	page := "https://digest.siriusfrk.ru/digests/2026-08-04"
	if got := InstantView(page, ""); got != page {
		t.Errorf("got %q, want the plain URL", got)
	}
	if got := InstantView("", "hash"); got != "" {
		t.Errorf("got %q for an empty page URL", got)
	}
	if strings.Contains(InstantView(page, ""), "t.me") {
		t.Error("no rhash must mean no wrapper")
	}
}

// The preview anchor must carry a zero-width space: an empty <a></a> is dropped
// by Telegram, and any visible character would show up in the post.
func TestPreviewAnchorIsInvisibleAndPointsToInstantView(t *testing.T) {
	got := PreviewAnchor("https://digest.siriusfrk.ru/digests/2026-08-04", "a273a344f8e462")

	if !strings.Contains(got, "​") {
		t.Errorf("anchor text is not a zero-width space: %q", got)
	}
	if !strings.Contains(got, "t.me/iv?url=") || !strings.Contains(got, "rhash=a273a344f8e462") {
		t.Errorf("anchor does not point at Instant View: %q", got)
	}
	// Nothing visible may leak into the message.
	inner := got[strings.Index(got, ">")+1 : strings.LastIndex(got, "</a>")]
	if strings.TrimSpace(strings.ReplaceAll(inner, "​", "")) != "" {
		t.Errorf("anchor shows visible text: %q", inner)
	}
}

func TestPreviewAnchorEmptyWithoutRHash(t *testing.T) {
	if got := PreviewAnchor("https://digest.siriusfrk.ru/x", ""); got != "" {
		t.Errorf("want no anchor without a template, got %q", got)
	}
}
