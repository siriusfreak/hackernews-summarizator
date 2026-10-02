package bot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
)

const (
	testToken = "123456:SECRET-token"
	testChat  = int64(-1001234567890)
)

// fakeTelegram is a Bot API server: getUpdates serves the queued batches in
// order (then nothing), and every other method is recorded and answered ok.
type fakeTelegram struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	batches [][]Update
	polls   []map[string]any // getUpdates bodies
	calls   []apiCall        // everything else
	// msgID, when set, is the message_id sendMessage answers with.
	msgID int64
}

type apiCall struct {
	method string
	body   []byte
}

func newFakeTelegram(t *testing.T, batches ...[]Update) *fakeTelegram {
	t.Helper()
	ft := &fakeTelegram{t: t, batches: batches}
	ft.srv = httptest.NewServer(http.HandlerFunc(ft.serve))
	t.Cleanup(ft.srv.Close)
	return ft
}

func (ft *fakeTelegram) serve(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+testToken+"/")
	if !ok {
		ft.t.Errorf("request to %q: wrong token or path", r.URL.Path)
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")

	if method == "getUpdates" {
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		ft.mu.Lock()
		ft.polls = append(ft.polls, req)
		var batch []Update
		if len(ft.batches) > 0 {
			batch, ft.batches = ft.batches[0], ft.batches[1:]
		}
		ft.mu.Unlock()
		if batch == nil {
			// A long poll with nothing new: hold briefly, like Telegram does.
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Millisecond):
			}
			batch = []Update{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		return
	}

	ft.mu.Lock()
	ft.calls = append(ft.calls, apiCall{method: method, body: body})
	msgID := ft.msgID
	ft.mu.Unlock()
	if method == "sendMessage" && msgID != 0 {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": msgID}})
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
}

func (ft *fakeTelegram) callsTo(method string) []apiCall {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	var out []apiCall
	for _, c := range ft.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

// answerFor returns the answerCallbackQuery body for one press, if sent.
func (ft *fakeTelegram) answerFor(callbackID string) (map[string]any, bool) {
	for _, c := range ft.callsTo("answerCallbackQuery") {
		var body map[string]any
		if err := json.Unmarshal(c.body, &body); err != nil {
			ft.t.Errorf("answerCallbackQuery body %q: %v", c.body, err)
			continue
		}
		if body["callback_query_id"] == callbackID {
			return body, true
		}
	}
	return nil, false
}

type researchCall struct {
	source, id, via string
	user            int64
}

// fakeResearcher answers every Request with the same result; block, when
// set, holds calls for the story "slow" until it is closed.
type fakeResearcher struct {
	mu      sync.Mutex
	calls   []researchCall
	req     domain.ResearchRequest
	outcome domain.ResearchOutcome
	err     error
	block   chan struct{}
}

func (f *fakeResearcher) Request(ctx context.Context, source, id, via string, user int64) (domain.ResearchRequest, domain.ResearchOutcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, researchCall{source, id, via, user})
	f.mu.Unlock()
	if f.block != nil && id == "slow" {
		select {
		case <-f.block:
		case <-ctx.Done():
			return domain.ResearchRequest{}, 0, ctx.Err()
		}
	}
	return f.req, f.outcome, f.err
}

func (f *fakeResearcher) recorded() []researchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]researchCall(nil), f.calls...)
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// startBot runs the listener against ft until the test ends.
func startBot(t *testing.T, ft *fakeTelegram, opts ...Option) {
	t.Helper()
	tg := telegram.NewClientWithOptions(testToken, "-1001234567890", "https://digest.example", "", telegram.WithAPIBase(ft.srv.URL))
	svc, err := New(tg, nil, nil, quietLogger(), opts...)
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

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func press(updateID int64, callbackID, data string, user int64) Update {
	return Update{UpdateID: updateID, CallbackQuery: &CallbackQuery{
		ID:      callbackID,
		From:    User{ID: user},
		Message: &Message{MessageID: 4242, Chat: Chat{ID: testChat, Type: "channel"}, Date: 1},
		Data:    data,
	}}
}

func assertJSON(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expectation %q: %v", want, err)
	}
	if !reflect.DeepEqual(got, w) {
		g, _ := json.Marshal(got)
		t.Errorf("request body\n got: %s\nwant: %s", g, want)
	}
}

func TestPressQueuesResearchAndAnswers(t *testing.T) {
	ft := newFakeTelegram(t, []Update{press(10, "cb-1", "rs:hackernews:49883539", 555)})
	fr := &fakeResearcher{outcome: domain.ResearchCreated, req: domain.ResearchRequest{Status: domain.ResearchQueued}}
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr, SiteBaseURL: "https://digest.example", UserDailyLimit: 3}))

	var answer map[string]any
	waitFor(t, "the toast", func() (ok bool) { answer, ok = ft.answerFor("cb-1"); return })
	assertJSON(t, answer, `{"callback_query_id":"cb-1","text":"Готовлю разбор и подкаст — обычно 10–15 минут. Ответ появится под этим постом."}`)

	want := []researchCall{{"hackernews", "49883539", "telegram", 555}}
	if got := fr.recorded(); !reflect.DeepEqual(got, want) {
		t.Errorf("Request calls = %+v, want %+v", got, want)
	}
	if edits := ft.callsTo("editMessageReplyMarkup"); len(edits) != 0 {
		t.Errorf("edited the post for a new request: %s", edits[0].body)
	}

	// getUpdates asks for presses and moves past the one it got.
	waitFor(t, "a second poll", func() bool { ft.mu.Lock(); defer ft.mu.Unlock(); return len(ft.polls) >= 2 })
	ft.mu.Lock()
	first, second := ft.polls[0], ft.polls[1]
	ft.mu.Unlock()
	if types, _ := first["allowed_updates"].([]any); !containsAny(types, "callback_query") {
		t.Errorf("allowed_updates = %v, want callback_query among them", first["allowed_updates"])
	}
	if second["offset"] != float64(11) {
		t.Errorf("offset after update 10 = %v, want 11", second["offset"])
	}
}

func containsAny(list []any, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestPressOnDoneResearchRelinksPost(t *testing.T) {
	tests := []struct {
		name     string
		req      domain.ResearchRequest
		siteBase string
		wantURL  string // "" = no edit
	}{
		{
			name:     "slug from the request",
			req:      domain.ResearchRequest{Status: domain.ResearchDone, DigestID: 12, DigestSlug: "story-hackernews-49883539"},
			siteBase: "https://digest.example/",
			wantURL:  "https://digest.example/digests/story-hackernews-49883539",
		},
		{
			name:     "digest gone",
			req:      domain.ResearchRequest{Status: domain.ResearchDone},
			siteBase: "https://digest.example",
		},
		{
			name:     "no site",
			req:      domain.ResearchRequest{Status: domain.ResearchDone, DigestSlug: "story-hackernews-49883539"},
			siteBase: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ft := newFakeTelegram(t, []Update{press(1, "cb-done", "rs:hackernews:49883539", 7)})
			fr := &fakeResearcher{outcome: domain.ResearchExisting, req: tt.req}
			startBot(t, ft, WithResearch(ResearchConfig{Service: fr, SiteBaseURL: tt.siteBase}))

			var answer map[string]any
			waitFor(t, "the toast", func() (ok bool) { answer, ok = ft.answerFor("cb-done"); return })
			assertJSON(t, answer, `{"callback_query_id":"cb-done","text":"Разбор готов — кнопка под постом ведёт на него."}`)

			if tt.wantURL == "" {
				// The edit follows the answer on the same worker; give it a
				// moment to show up if it (wrongly) is coming.
				time.Sleep(50 * time.Millisecond)
				if edits := ft.callsTo("editMessageReplyMarkup"); len(edits) != 0 {
					t.Errorf("edited the post: %s", edits[0].body)
				}
				return
			}
			waitFor(t, "the edit", func() bool { return len(ft.callsTo("editMessageReplyMarkup")) == 1 })
			var body map[string]any
			_ = json.Unmarshal(ft.callsTo("editMessageReplyMarkup")[0].body, &body)
			assertJSON(t, body, `{"chat_id":"-1001234567890","message_id":4242,
				"reply_markup":{"inline_keyboard":[[{"text":"📖 Разбор","url":"`+tt.wantURL+`"}]]}}`)
		})
	}
}

func TestPressWithoutResearcherSaysDisabled(t *testing.T) {
	ft := newFakeTelegram(t, []Update{press(1, "cb-off", "rs:hackernews:1", 7)})
	startBot(t, ft) // no WithResearch

	var answer map[string]any
	waitFor(t, "the toast", func() (ok bool) { answer, ok = ft.answerFor("cb-off"); return })
	assertJSON(t, answer, `{"callback_query_id":"cb-off","text":"Разборы сейчас выключены."}`)
}

func TestPressWithUnknownDataOnlyStopsSpinner(t *testing.T) {
	ft := newFakeTelegram(t, []Update{press(1, "cb-x", "something-else", 7)})
	fr := &fakeResearcher{outcome: domain.ResearchCreated}
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr}))

	var answer map[string]any
	waitFor(t, "the answer", func() (ok bool) { answer, ok = ft.answerFor("cb-x"); return })
	assertJSON(t, answer, `{"callback_query_id":"cb-x"}`)
	if n := len(fr.recorded()); n != 0 {
		t.Errorf("Request called %d times for foreign callback data", n)
	}
}

func TestPressWhenServiceFails(t *testing.T) {
	ft := newFakeTelegram(t, []Update{press(1, "cb-err", "rs:hackernews:1", 7)})
	fr := &fakeResearcher{err: errors.New("db down")}
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr}))

	var answer map[string]any
	waitFor(t, "the toast", func() (ok bool) { answer, ok = ft.answerFor("cb-err"); return })
	assertJSON(t, answer, `{"callback_query_id":"cb-err","text":"Не получилось принять заявку — попробуйте чуть позже."}`)
}

// A research service that hangs (a database that does not answer) must not
// spend the whole press budget: the fallback toast still reaches the user.
func TestPressWhenServiceHangs(t *testing.T) {
	oldCallback, oldRequest := callbackTimeout, requestTimeout
	callbackTimeout, requestTimeout = 600*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { callbackTimeout, requestTimeout = oldCallback, oldRequest })

	ft := newFakeTelegram(t, []Update{press(1, "cb-hung", "rs:hackernews:slow", 7)})
	fr := &fakeResearcher{outcome: domain.ResearchCreated, block: make(chan struct{})} // never released
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr}))

	var answer map[string]any
	waitFor(t, "the fallback toast", func() (ok bool) { answer, ok = ft.answerFor("cb-hung"); return })
	assertJSON(t, answer, `{"callback_query_id":"cb-hung","text":"Не получилось принять заявку — попробуйте чуть позже."}`)
}

func TestPressesOutsideTheChatAreIgnored(t *testing.T) {
	other := press(1, "cb-other-chat", "rs:hackernews:1", 7)
	other.CallbackQuery.Message.Chat.ID = -100999
	fromBot := press(2, "cb-bot", "rs:hackernews:1", 7)
	fromBot.CallbackQuery.From.IsBot = true
	inline := press(3, "cb-inline", "rs:hackernews:1", 7)
	inline.CallbackQuery.Message = nil
	// The last press is valid; the dispatch is sequential, so once it is
	// answered the ones before it have been filtered.
	ft := newFakeTelegram(t, []Update{other, fromBot, inline, press(4, "cb-ok", "rs:hackernews:2", 8)})
	fr := &fakeResearcher{outcome: domain.ResearchCreated}
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr}))

	waitFor(t, "the valid press", func() (ok bool) { _, ok = ft.answerFor("cb-ok"); return })
	if got, want := fr.recorded(), []researchCall{{"hackernews", "2", "telegram", 8}}; !reflect.DeepEqual(got, want) {
		t.Errorf("Request calls = %+v, want only %+v", got, want)
	}
	if n := len(ft.callsTo("answerCallbackQuery")); n != 1 {
		t.Errorf("answered %d presses, want only the valid one", n)
	}
}

// A slow research service must not hold up getUpdates or the other presses.
func TestSlowPressDoesNotBlockPolling(t *testing.T) {
	ft := newFakeTelegram(t,
		[]Update{press(1, "cb-slow", "rs:hackernews:slow", 7)},
		[]Update{press(2, "cb-fast", "rs:hackernews:fast", 8)},
	)
	fr := &fakeResearcher{outcome: domain.ResearchCreated, block: make(chan struct{})}
	startBot(t, ft, WithResearch(ResearchConfig{Service: fr}))

	waitFor(t, "the second press answered while the first is stuck", func() (ok bool) { _, ok = ft.answerFor("cb-fast"); return })
	if _, ok := ft.answerFor("cb-slow"); ok {
		t.Fatal("the stuck press was answered before it was released")
	}
	close(fr.block)
	waitFor(t, "the released press", func() (ok bool) { _, ok = ft.answerFor("cb-slow"); return })
}

func TestToastFor(t *testing.T) {
	existing := func(status string) domain.ResearchRequest { return domain.ResearchRequest{Status: status} }
	tests := []struct {
		name    string
		req     domain.ResearchRequest
		outcome domain.ResearchOutcome
		limit   int
		want    string
	}{
		{"created", existing(domain.ResearchQueued), domain.ResearchCreated, 3, "Готовлю разбор и подкаст — обычно 10–15 минут. Ответ появится под этим постом."},
		{"existing queued", existing(domain.ResearchQueued), domain.ResearchExisting, 3, "Разбор уже готовится — появится под постом."},
		{"existing running", existing(domain.ResearchRunning), domain.ResearchExisting, 3, "Разбор уже готовится — появится под постом."},
		{"existing done", existing(domain.ResearchDone), domain.ResearchExisting, 3, "Разбор готов — кнопка под постом ведёт на него."},
		{"existing failed", existing(domain.ResearchFailed), domain.ResearchExisting, 3, "Разбор не получился — попробуйте ещё раз через час."},
		{"limited", domain.ResearchRequest{}, domain.ResearchLimited, 3, "На сегодня лимит разборов исчерпан — попробуйте завтра."},
		{"user limited 1", domain.ResearchRequest{}, domain.ResearchUserLimited, 1, "Вы уже заказали 1 разбор сегодня — попробуйте завтра."},
		{"user limited 3", domain.ResearchRequest{}, domain.ResearchUserLimited, 3, "Вы уже заказали 3 разбора сегодня — попробуйте завтра."},
		{"user limited 5", domain.ResearchRequest{}, domain.ResearchUserLimited, 5, "Вы уже заказали 5 разборов сегодня — попробуйте завтра."},
		{"user limited unknown", domain.ResearchRequest{}, domain.ResearchUserLimited, 0, "Вы уже исчерпали свой лимит разборов на сегодня — попробуйте завтра."},
		{"unknown story", domain.ResearchRequest{}, domain.ResearchUnknownStory, 3, "Для этого поста разбор недоступен."},
		{"disabled", domain.ResearchRequest{}, domain.ResearchDisabled, 3, "Разборы сейчас выключены."},
		{"unknown outcome", domain.ResearchRequest{}, domain.ResearchOutcome(99), 3, "Не получилось принять заявку — попробуйте чуть позже."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toastFor(tt.req, tt.outcome, tt.limit)
			if got != tt.want {
				t.Errorf("toast = %q, want %q", got, tt.want)
			}
			if n := len([]rune(got)); n > 200 {
				t.Errorf("toast is %d characters, Telegram shows 200", n)
			}
		})
	}
}

func TestPluralRu(t *testing.T) {
	forms := map[int]string{
		0: "разборов", 1: "разбор", 2: "разбора", 3: "разбора", 4: "разбора", 5: "разборов",
		10: "разборов", 11: "разборов", 12: "разборов", 14: "разборов", 20: "разборов",
		21: "разбор", 22: "разбора", 25: "разборов", 101: "разбор", 111: "разборов",
		112: "разборов", 122: "разбора",
	}
	for n, want := range forms {
		if got := pluralRu(n, "разбор", "разбора", "разборов"); got != want {
			t.Errorf("pluralRu(%d) = %q, want %q", n, got, want)
		}
	}
}

// getUpdates is logged on every failure while Telegram is unreachable, so
// its error must not carry the token that the request URL embeds.
func TestGetUpdatesErrorHidesToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	tg := telegram.NewClientWithOptions(testToken, "-1001234567890", "", "", telegram.WithAPIBase("http://"+addr))
	svc, err := New(tg, nil, nil, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.getUpdates(context.Background(), 0, 0)
	if err == nil {
		t.Fatal("expected an error from a closed port")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error leaks the bot token: %v", err)
	}
}
