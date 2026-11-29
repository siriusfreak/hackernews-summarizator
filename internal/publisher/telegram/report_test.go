package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"hackernews-summarizator/internal/domain"
)

func reportStory(i int, text string) domain.Summary {
	id := fmt.Sprintf("%d", 1000+i)
	return domain.Summary{
		StoryID: id, SourceName: "hackernews", Title: fmt.Sprintf("Story <%d> & co", i),
		ArticleURL: "https://example.com/a?x=1&y=" + id, DiscussURL: "https://news.ycombinator.com/item?id=" + id,
		Text: "TL;DR: " + text + "\n\n- bullet",
	}
}

type sentMessage struct {
	Text        string                `json:"text"`
	NoPreview   bool                  `json:"disable_web_page_preview"`
	ReplyMarkup *inlineKeyboardMarkup `json:"reply_markup"`
}

func decodeSent(t *testing.T, c apiCall) sentMessage {
	t.Helper()
	var m sentMessage
	if err := json.Unmarshal(c.body, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPublishReportListsStoriesWithNumberedButtons(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, replyID(77), WithResearchButton(true))
	stories := []domain.Summary{reportStory(1, "Первая идея."), reportStory(2, "Вторая идея.")}

	posts, err := c.PublishReport(context.Background(), "<b>HN</b>", stories)
	if err != nil {
		t.Fatalf("PublishReport: %v", err)
	}
	if len(posts) != 1 || posts[0].MessageID != 77 || len(posts[0].Stories) != 2 {
		t.Fatalf("posts = %+v", posts)
	}
	if posts[0].Stories[1].ReportPos != 2 {
		t.Errorf("ReportPos = %d, want 2", posts[0].Stories[1].ReportPos)
	}
	m := decodeSent(t, rc.only(t))
	wantItem := `<b>1.</b> <a href="https://digest.example/stories/hackernews/1001">Story &lt;1&gt; &amp; co</a>` +
		"\nПервая идея.\n" +
		`<a href="https://example.com/a?x=1&amp;y=1001">статья</a> · <a href="https://news.ycombinator.com/item?id=1001">обсуждение</a>`
	if !strings.HasPrefix(m.Text, "<b>HN</b>\n\n"+wantItem+"\n\n<b>2.</b>") {
		t.Errorf("text:\n%s", m.Text)
	}
	if strings.Contains(m.Text, "bullet") {
		t.Error("the bullets went into the report; only the main idea should")
	}
	if !m.NoPreview {
		t.Error("a report must not unfurl its first link")
	}
	kb := m.ReplyMarkup.InlineKeyboard
	if len(kb) != 1 || len(kb[0]) != 2 || kb[0][0].Text != "🔎 1" || kb[0][1].CallbackData != "rs:hackernews:1002" {
		t.Errorf("keyboard = %+v", kb)
	}
}

func TestPublishReportSplitsLongListsAndStopsAtFailure(t *testing.T) {
	long := strings.Repeat("слово ", 40)
	var stories []domain.Summary
	for i := 1; i <= 30; i++ {
		stories = append(stories, reportStory(i, long))
	}
	var n atomic.Int64
	rc := &recorder{}
	c := researchClient(t, rc, func(w http.ResponseWriter) {
		if n.Add(1) == 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Gateway"}`))
			return
		}
		okReply(w, 100+n.Load())
	}, WithResearchButton(true))

	posts, err := c.PublishReport(context.Background(), "<b>HN</b>", stories)
	if err == nil {
		t.Fatal("want the failed third post's error")
	}
	if len(posts) != 2 {
		t.Fatalf("posts before the failure = %d, want 2", len(posts))
	}
	for i, call := range rc.calls {
		m := decodeSent(t, call)
		if l := visibleLen(m.Text); l > 4096 {
			t.Errorf("post %d: %d visible units, over the limit", i, l)
		}
		if i > 0 && !strings.Contains(m.Text, "(продолжение)") {
			t.Errorf("post %d is not marked as a continuation", i)
		}
	}
	// Numbering goes on across posts.
	first := posts[1].Stories[0]
	if first.ReportPos != len(posts[0].Stories)+1 {
		t.Errorf("second post starts at %d", first.ReportPos)
	}
}

func TestSetPostButtonURLRebuildsReportKeyboard(t *testing.T) {
	rc := &recorder{}
	items := func(_ context.Context, id int64) ([]domain.ReportItem, error) {
		if id != 77 {
			return nil, nil
		}
		return []domain.ReportItem{
			{Pos: 1, Source: "hackernews", ExternalID: "1001"},
			{Pos: 2, Source: "hackernews", ExternalID: "1002", DigestSlug: "deep-dive"},
		}, nil
	}
	c := researchClient(t, rc, replyID(1), WithReportItems(items))

	if err := c.SetPostButtonURL(context.Background(), 77, ResearchLinkText, "https://digest.example/digests/deep-dive"); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, rc.only(t).body, `{"chat_id":"@hn_digest","message_id":77,"reply_markup":{"inline_keyboard":[[
		{"text":"🔎 1","callback_data":"rs:hackernews:1001"},
		{"text":"📖 2","url":"https://digest.example/digests/deep-dive"}
	]]}}`)

	// A story's own post keeps the single link button.
	rc.calls = nil
	if err := c.SetPostButtonURL(context.Background(), 5, ResearchLinkText, "https://x/d"); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, rc.only(t).body, `{"chat_id":"@hn_digest","message_id":5,"reply_markup":{"inline_keyboard":[[
		{"text":"📖 Разбор","url":"https://x/d"}]]}}`)
}

func TestSetPostButtonURLReportLookupFails(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, replyID(1), WithReportItems(func(context.Context, int64) ([]domain.ReportItem, error) {
		return nil, errors.New("db down")
	}))
	if err := c.SetPostButtonURL(context.Background(), 77, ResearchLinkText, "https://x/d"); err == nil {
		t.Fatal("want the lookup error, not a keyboard that drops the other buttons")
	}
	if len(rc.calls) != 0 {
		t.Errorf("calls = %d, want none", len(rc.calls))
	}
}

func TestRuPlural(t *testing.T) {
	for n, want := range map[int]string{1: "a", 2: "b", 4: "b", 5: "c", 11: "c", 12: "c", 21: "a", 22: "b", 111: "c"} {
		if got := RuPlural(n, "a", "b", "c"); got != want {
			t.Errorf("RuPlural(%d) = %s, want %s", n, got, want)
		}
	}
}
