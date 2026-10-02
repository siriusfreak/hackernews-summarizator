package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"hackernews-summarizator/internal/domain"
)

// apiCall is one JSON Bot API request as the server saw it.
type apiCall struct {
	path string
	body []byte
}

// recorder is a fake Bot API: it keeps every request and answers with reply.
type recorder struct {
	mu    sync.Mutex
	calls []apiCall
}

func (rc *recorder) handler(t *testing.T, reply func(w http.ResponseWriter)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		rc.mu.Lock()
		rc.calls = append(rc.calls, apiCall{path: r.URL.Path, body: body})
		rc.mu.Unlock()
		reply(w)
	}
}

func (rc *recorder) only(t *testing.T) apiCall {
	t.Helper()
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.calls) != 1 {
		t.Fatalf("API calls = %d, want 1", len(rc.calls))
	}
	return rc.calls[0]
}

// assertJSON compares the request body with want as JSON values: key order
// and spacing do not matter, but every key and value does — an extra field
// fails the test as surely as a missing one.
func assertJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("request body %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expectation %q: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("request body\n got: %s\nwant: %s", got, want)
	}
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func researchClient(t *testing.T, rc *recorder, reply func(w http.ResponseWriter), opts ...Option) *Client {
	t.Helper()
	c := testClient(t, rc.handler(t, reply))
	for _, o := range opts {
		o(c)
	}
	return c
}

func replyID(id int64) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { okReply(w, id) }
}

var story = domain.Summary{
	StoryID:    "49883539",
	SourceName: "hackernews",
	Title:      "California farmers are struggling to sell grapes",
	ArticleURL: "https://www.kqed.org/news/12101534",
	DiscussURL: "https://news.ycombinator.com/item?id=49883539",
	Text:       "TL;DR: Виноградарям некуда продавать урожай.\n\n- пункт",
	Tags:       []string{"#Wine"},
}

func TestPublishAttachesResearchButton(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, replyID(4242), WithResearchButton(true))

	id, err := c.Publish(context.Background(), story)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if id != 4242 {
		t.Errorf("message id = %d, want 4242", id)
	}
	call := rc.only(t)
	if call.path != "/bot"+testToken+"/sendMessage" {
		t.Errorf("path = %q", call.path)
	}
	assertJSON(t, call.body, `{
		"chat_id": "@hn_digest",
		"text": `+jsonString(t, formatMessage(story, "https://digest.example", ""))+`,
		"parse_mode": "HTML",
		"disable_web_page_preview": false,
		"reply_markup": {"inline_keyboard": [[
			{"text": "🔎 Разбор и подкаст", "callback_data": "rs:hackernews:49883539"}
		]]}
	}`)
}

func TestPublishWithoutResearchButton(t *testing.T) {
	for name, opts := range map[string][]Option{
		"default":      nil,
		"explicit off": {WithResearchButton(false)},
	} {
		t.Run(name, func(t *testing.T) {
			rc := &recorder{}
			c := researchClient(t, rc, replyID(7), opts...)

			id, err := c.Publish(context.Background(), story)
			if err != nil || id != 7 {
				t.Fatalf("Publish = %d, %v", id, err)
			}
			assertJSON(t, rc.only(t).body, `{
				"chat_id": "@hn_digest",
				"text": `+jsonString(t, formatMessage(story, "https://digest.example", ""))+`,
				"parse_mode": "HTML",
				"disable_web_page_preview": false
			}`)
		})
	}
}

// The bot's answer to a link posted in the chat: a reply that returns its id
// and carries the research button only when both the bot (which stored the
// story) and the client's switch ask for it.
func TestPublishReplyResearchButton(t *testing.T) {
	ondemand := story
	ondemand.SourceName, ondemand.StoryID, ondemand.DiscussURL = "ondemand", "ondemand-0123456789abcdef", ""
	button := `"reply_markup": {"inline_keyboard": [[
		{"text": "🔎 Разбор и подкаст", "callback_data": "rs:ondemand:ondemand-0123456789abcdef"}
	]]},`
	tests := []struct {
		name       string
		opts       []Option
		research   bool
		wantButton bool
	}{
		{"stored story, button on", []Option{WithResearchButton(true)}, true, true},
		{"story not stored", []Option{WithResearchButton(true)}, false, false},
		{"button off", nil, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &recorder{}
			c := researchClient(t, rc, replyID(91), tt.opts...)

			id, err := c.PublishReply(context.Background(), 90, ondemand, tt.research)
			if err != nil || id != 91 {
				t.Fatalf("PublishReply = %d, %v; want 91", id, err)
			}
			markup := ""
			if tt.wantButton {
				markup = button
			}
			assertJSON(t, rc.only(t).body, `{
				"chat_id": "@hn_digest",
				"text": `+jsonString(t, formatMessage(ondemand, "https://digest.example", ""))+`,
				"parse_mode": "HTML",
				"disable_web_page_preview": false,
				`+markup+`
				"reply_to_message_id": 90,
				"allow_sending_without_reply": true
			}`)
		})
	}
}

// callback_data over 64 bytes fails the whole sendMessage; the post must go
// out without the button instead.
func TestPublishOmitsButtonThatCannotBeEncoded(t *testing.T) {
	const prefix = len("rs:hackernews:")
	tests := []struct {
		name       string
		source, id string
		wantButton bool
	}{
		{"exactly 64 bytes", "hackernews", strings.Repeat("9", 64-prefix), true},
		{"65 bytes", "hackernews", strings.Repeat("9", 65-prefix), false},
		{"no story id", "hackernews", "", false},
		{"no source", "", "1", false},
		{"colon in source", "hacker:news", "1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &recorder{}
			c := researchClient(t, rc, replyID(1), WithResearchButton(true))

			s := story
			s.SourceName, s.StoryID = tt.source, tt.id
			if _, err := c.Publish(context.Background(), s); err != nil {
				t.Fatalf("Publish: %v", err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(rc.only(t).body, &body); err != nil {
				t.Fatal(err)
			}
			_, has := body["reply_markup"]
			if has != tt.wantButton {
				t.Errorf("reply_markup present = %v, want %v (%s)", has, tt.wantButton, body["reply_markup"])
			}
		})
	}
}

func TestResearchCallbackDataRoundTrip(t *testing.T) {
	data, ok := ResearchCallbackData("hackernews", "49883539")
	if !ok || data != "rs:hackernews:49883539" {
		t.Fatalf("ResearchCallbackData = %q, %v", data, ok)
	}
	source, id, ok := ParseResearchCallback(data)
	if !ok || source != "hackernews" || id != "49883539" {
		t.Errorf("ParseResearchCallback(%q) = %q, %q, %v", data, source, id, ok)
	}

	// The id is the rest of the string, colons included.
	if data, ok := ResearchCallbackData("src", "a:b"); !ok {
		t.Errorf("id with a colon rejected")
	} else if s, id, ok := ParseResearchCallback(data); !ok || s != "src" || id != "a:b" {
		t.Errorf("round trip of an id with a colon = %q, %q, %v", s, id, ok)
	}

	for _, bad := range []string{"", "rs:", "rs:hackernews", "rs:hackernews:", "rs::1", "xx:hackernews:1", "hackernews:1", "RS:hackernews:1"} {
		if s, id, ok := ParseResearchCallback(bad); ok {
			t.Errorf("ParseResearchCallback(%q) = %q, %q, true; want rejected", bad, s, id)
		}
	}
}

func TestAnswerCallbackSendsExactJSON(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		alert bool
		want  string
	}{
		{
			name: "toast",
			text: "Разбор уже готовится — появится под постом.",
			want: `{"callback_query_id":"cb-1","text":"Разбор уже готовится — появится под постом."}`,
		},
		{
			name: "alert", text: "Разборы сейчас выключены.", alert: true,
			want: `{"callback_query_id":"cb-1","text":"Разборы сейчас выключены.","show_alert":true}`,
		},
		{name: "spinner only", want: `{"callback_query_id":"cb-1"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &recorder{}
			c := researchClient(t, rc, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"ok":true,"result":true}`)) })

			if err := c.AnswerCallback(context.Background(), "cb-1", tt.text, tt.alert); err != nil {
				t.Fatalf("AnswerCallback: %v", err)
			}
			call := rc.only(t)
			if call.path != "/bot"+testToken+"/answerCallbackQuery" {
				t.Errorf("path = %q", call.path)
			}
			assertJSON(t, call.body, tt.want)
		})
	}
}

func TestAnswerCallbackClipsLongText(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"ok":true,"result":true}`)) })

	// Emoji are two UTF-16 units each: a rune count would let this through.
	if err := c.AnswerCallback(context.Background(), "cb", strings.Repeat("🔎", 150), false); err != nil {
		t.Fatal(err)
	}
	var body answerCallbackRequest
	if err := json.Unmarshal(rc.only(t).body, &body); err != nil {
		t.Fatal(err)
	}
	if n := len(utf16.Encode([]rune(body.Text))); n > maxCallbackAnswer {
		t.Errorf("text is %d UTF-16 units, limit %d", n, maxCallbackAnswer)
	}
	if !strings.HasSuffix(body.Text, "🔎…") {
		t.Errorf("clipped text ends with %q, want a whole emoji and an ellipsis", body.Text[len(body.Text)-8:])
	}

	if clipUTF16("короткий", 200) != "короткий" {
		t.Error("a short text was changed")
	}
}

func TestAnswerCallbackReportsTooOldQuery(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: query is too old and response timeout expired or query ID is invalid"}`))
	})
	err := c.AnswerCallback(context.Background(), "cb", "x", false)
	if err == nil || !strings.Contains(err.Error(), "query is too old") {
		t.Errorf("err = %v, want the API description", err)
	}
	if err := c.AnswerCallback(context.Background(), "", "x", false); err == nil {
		t.Error("empty callback id accepted")
	}
}

func TestAnnounceReplySendsExactJSON(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, replyID(5151))

	html := `<b>Разбор: Виноград никому не нужен</b>` + "\n\nДва предложения.\n\n" +
		`<a href="https://digest.example/digests/story-hackernews-49883539">Читать разбор →</a>` +
		"\nПодкаст будет здесь через несколько минут."
	id, err := c.AnnounceReply(context.Background(), 4242, html)
	if err != nil {
		t.Fatalf("AnnounceReply: %v", err)
	}
	if id != 5151 {
		t.Errorf("message id = %d, want 5151", id)
	}
	call := rc.only(t)
	if call.path != "/bot"+testToken+"/sendMessage" {
		t.Errorf("path = %q", call.path)
	}
	assertJSON(t, call.body, `{
		"chat_id": "@hn_digest",
		"text": `+jsonString(t, html)+`,
		"parse_mode": "HTML",
		"disable_web_page_preview": false,
		"reply_parameters": {"message_id": 4242, "allow_sending_without_reply": true}
	}`)
}

func TestAnnounceReplyRefusesTopLevelPost(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, replyID(1))
	if _, err := c.AnnounceReply(context.Background(), 0, "<b>x</b>"); err == nil {
		t.Fatal("AnnounceReply with no message to reply to succeeded")
	}
	if len(rc.calls) != 0 {
		t.Errorf("reached the API %d times", len(rc.calls))
	}
}

func TestSetPostButtonURLSendsExactJSON(t *testing.T) {
	rc := &recorder{}
	// editMessageReplyMarkup answers with the edited Message; "true" is what
	// it returns for inline messages — both must count as success.
	for _, result := range []string{`{"message_id":77}`, `true`} {
		rc.calls = nil
		c := researchClient(t, rc, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"ok":true,"result":` + result + `}`)) })

		err := c.SetPostButtonURL(context.Background(), 77, ResearchLinkText, "https://digest.example/digests/story-hackernews-49883539")
		if err != nil {
			t.Fatalf("result %s: SetPostButtonURL: %v", result, err)
		}
		call := rc.only(t)
		if call.path != "/bot"+testToken+"/editMessageReplyMarkup" {
			t.Errorf("path = %q", call.path)
		}
		assertJSON(t, call.body, `{
			"chat_id": "@hn_digest",
			"message_id": 77,
			"reply_markup": {"inline_keyboard": [[
				{"text": "📖 Разбор", "url": "https://digest.example/digests/story-hackernews-49883539"}
			]]}
		}`)
	}
}

func TestSetPostButtonURLNotModifiedIsSuccess(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message is not modified: specified new message content and reply markup are exactly the same as a current content and reply markup of the message"}`))
	})
	if err := c.SetPostButtonURL(context.Background(), 77, ResearchLinkText, "https://digest.example/digests/x"); err != nil {
		t.Errorf("re-applying the same button failed: %v", err)
	}
}

func TestSetPostButtonURLReportsOtherErrors(t *testing.T) {
	rc := &recorder{}
	c := researchClient(t, rc, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`))
	})
	err := c.SetPostButtonURL(context.Background(), 77, ResearchLinkText, "https://digest.example/digests/x")
	var apiErr *APIError
	if err == nil || !strings.Contains(err.Error(), "message to edit not found") || !errors.As(err, &apiErr) || apiErr.Code != 400 {
		t.Errorf("err = %v, want the API error", err)
	}

	for _, bad := range []struct {
		id        int64
		text, url string
	}{{0, "t", "https://x"}, {1, "", "https://x"}, {1, "t", ""}} {
		if err := c.SetPostButtonURL(context.Background(), bad.id, bad.text, bad.url); err == nil {
			t.Errorf("SetPostButtonURL(%d, %q, %q) accepted", bad.id, bad.text, bad.url)
		}
	}
	if len(rc.calls) != 1 {
		t.Errorf("invalid edits reached the API: %d calls", len(rc.calls))
	}
}
