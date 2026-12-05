package bot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
)

// fakeFetcher answers every fetch with content.
type fakeFetcher struct{ content domain.FetchedContent }

func (f fakeFetcher) Fetch(ctx context.Context, s domain.Story) (domain.FetchedContent, error) {
	return f.content, nil
}

// fakeSummarizer builds the summary as the agent does: from the story, with
// a TL;DR and tags.
type fakeSummarizer struct{}

func (fakeSummarizer) Summarize(ctx context.Context, s domain.Story, c domain.FetchedContent) (domain.Summary, error) {
	return domain.Summary{
		StoryID: s.ExternalID, SourceName: s.SourceName, Title: s.Title, ArticleURL: s.URL, DiscussURL: s.DiscussURL,
		Text: "TL;DR: Strata запускает 125B MoE на игровом ПК.\n\n- пункт", Tags: []string{"#LLM"}, GeneratedAt: time.Now(),
	}, nil
}

// fakeStories records every save; err fails them all.
type fakeStories struct {
	mu    sync.Mutex
	saved []domain.Summary
	err   error
}

func (f *fakeStories) SaveOnDemand(ctx context.Context, s domain.Summary) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saved = append(f.saved, s)
	return f.err
}

func (f *fakeStories) saves() []domain.Summary {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.Summary(nil), f.saved...)
}

const strataURL = "https://github.com/Niko1221/Strata"

// linkPost is the channel post a link arrives in.
func linkPost(updateID, msgID int64, text string) Update {
	return Update{UpdateID: updateID, ChannelPost: &Message{
		MessageID: msgID, Chat: Chat{ID: testChat, Type: "channel"}, Date: time.Now().Unix(), Text: text,
	}}
}

// startOnDemandBot runs the listener with a fetcher, a summarizer and a
// client that puts the research button under posts, as main wires it.
func startOnDemandBot(t *testing.T, ft *fakeTelegram, content domain.FetchedContent, opts ...Option) {
	t.Helper()
	tg := telegram.NewClientWithOptions(testToken, "-1001234567890", "https://digest.example", "",
		telegram.WithAPIBase(ft.srv.URL), telegram.WithResearchButton(true))
	svc, err := New(tg, fakeFetcher{content}, fakeSummarizer{}, quietLogger(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = svc.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("listener did not stop")
		}
	})
}

func (ft *fakeTelegram) reply(t *testing.T) map[string]any {
	t.Helper()
	var body map[string]any
	waitFor(t, "the reply", func() bool { return len(ft.callsTo("sendMessage")) > 0 })
	if err := json.Unmarshal(ft.callsTo("sendMessage")[0].body, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// The reply to a posted link is stored before it goes out, so its
// «Подробнее →» opens the story's page and its research button finds the
// story; its id is stored after, for the deep dive to reply under. The
// pasted Strata reply had a dead link, no button and "github.com" for a
// title.
func TestOnDemandReplyIsStoredWithButton(t *testing.T) {
	ft := newFakeTelegram(t, []Update{linkPost(1, 700, "глянь "+strataURL)})
	ft.msgID = 701
	st := &fakeStories{}
	startOnDemandBot(t, ft, domain.FetchedContent{
		ArticleText: "GITHUB REPOSITORY Niko1221/Strata", Repo: "Niko1221/Strata",
		Title: "Niko1221/Strata — Qwen3.8-Flash-Next on any consumer hardware",
	}, WithStories(st))

	body := ft.reply(t)
	id := ondemandID(strataURL)
	waitFor(t, "the reply id stored", func() bool { return len(st.saves()) == 2 })
	saves := st.saves()
	if saves[0].TelegramMsgID != 0 || saves[1].TelegramMsgID != 701 {
		t.Errorf("saved post ids %d then %d, want 0 then 701", saves[0].TelegramMsgID, saves[1].TelegramMsgID)
	}
	s := saves[1]
	if s.SourceName != domain.SourceOnDemand || s.StoryID != id || s.ArticleURL != strataURL ||
		s.Title != "Niko1221/Strata — Qwen3.8-Flash-Next on any consumer hardware" {
		t.Errorf("saved %+v", s)
	}

	if body["reply_to_message_id"] != float64(700) {
		t.Errorf("reply_to_message_id = %v", body["reply_to_message_id"])
	}
	text, _ := body["text"].(string)
	page := "https://digest.example/stories/ondemand/" + id
	for _, want := range []string{
		`<a href="` + page + `">Подробнее →</a>`,
		"<b>Niko1221/Strata — Qwen3.8-Flash-Next on any consumer hardware</b>",
		`<a href="` + strataURL + `">Статья</a>`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("reply text lacks %q:\n%s", want, text)
		}
	}
	markup, _ := json.Marshal(body["reply_markup"])
	if want := `{"inline_keyboard":[[{"callback_data":"rs:ondemand:` + id + `","text":"🔎 Разбор и подкаст"}]]}`; string(markup) != want {
		t.Errorf("reply_markup = %s, want %s", markup, want)
	}
}

// A summary the store refused goes out without what needs it: no page link,
// no button. The headline falls back to the host when the fetch had none.
func TestOnDemandReplyWhenNotStored(t *testing.T) {
	for name, opts := range map[string][]Option{
		"store fails": {WithStories(&fakeStories{err: errors.New("db down")})},
		"no store":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			ft := newFakeTelegram(t, []Update{linkPost(1, 700, "https://example.com/post")})
			ft.msgID = 701
			startOnDemandBot(t, ft, domain.FetchedContent{ArticleText: "page"}, opts...)

			body := ft.reply(t)
			text, _ := body["text"].(string)
			if strings.Contains(text, "Подробнее") || strings.Contains(text, "/stories/") {
				t.Errorf("an unstored reply links its page:\n%s", text)
			}
			if !strings.Contains(text, "<b>example.com</b>") {
				t.Errorf("headline is not the host:\n%s", text)
			}
			if _, ok := body["reply_markup"]; ok {
				t.Errorf("an unstored reply has a button: %v", body["reply_markup"])
			}
		})
	}
}
