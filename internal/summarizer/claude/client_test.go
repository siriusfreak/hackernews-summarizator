package claude

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/summarizer"
)

func fakeAPI(t *testing.T, reply string) (*Client, *map[string]any) {
	t.Helper()
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "key" {
			t.Errorf("unexpected request %s key=%q", r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	c := NewClient("key", "claude-haiku-5-5", "low", "Russian", option.WithBaseURL(srv.URL), option.WithMaxRetries(0))
	return c, &body
}

var (
	story   = domain.Story{ExternalID: "1", SourceName: "hackernews", Title: "Rust 2.0", URL: "https://a.example", DiscussURL: "https://hn.example"}
	content = domain.FetchedContent{ArticleText: "Статья.", Comments: "Комментарии."}
)

func TestSummarize(t *testing.T) {
	c, body := fakeAPI(t, `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5",
		"content":[{"type":"thinking","thinking":"","signature":"s"},{"type":"text","text":"TL;DR: "},{"type":"text","text":"всё."}],
		"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	s, err := c.Summarize(context.Background(), story, content)
	if err != nil {
		t.Fatal(err)
	}
	if s.Text != "TL;DR: всё." || s.StoryID != "1" || s.Title != "Rust 2.0" || s.ArticleURL != "https://a.example" || s.GeneratedAt.IsZero() {
		t.Errorf("summary %+v", s)
	}
	b := *body
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking", "stream"} {
		if _, ok := b[k]; ok {
			t.Errorf("%s must not be sent", k)
		}
	}
	if b["model"] != "claude-haiku-5-5" || b["max_tokens"] != float64(maxTokens) || b["output_config"].(map[string]any)["effort"] != "low" {
		t.Errorf("request %v", b)
	}
	if sys := b["system"].([]any)[0].(map[string]any)["text"]; sys != summarizer.DirectSystemPrompt("Russian") {
		t.Errorf("system %v", sys)
	}
	msgs, _ := json.Marshal(b["messages"])
	if !strings.Contains(string(msgs), `Title: Rust 2.0\n\nArticle:\nСтатья.`) || !strings.Contains(string(msgs), `"role":"user"`) {
		t.Errorf("messages %s", msgs)
	}
}

func TestSummarizeFailures(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"refusal", `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],
			"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"nope"},"usage":{"input_tokens":1,"output_tokens":0}}`, "refused: cyber nope"},
		{"no text", `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5",
			"content":[{"type":"thinking","thinking":"","signature":"s"}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":1}}`, `no text (stop_reason "max_tokens")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeAPI(t, tc.reply)
			if _, err := c.Summarize(context.Background(), story, content); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
		})
	}
}
