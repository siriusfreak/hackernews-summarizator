package provider

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"
	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/model/claude"
	"hackernews-summarizator/internal/model/openaicompat"
	claudesum "hackernews-summarizator/internal/summarizer/claude"
	"hackernews-summarizator/internal/summarizer/nebius"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func tokenFactory() *config.Config {
	return &config.Config{
		NebiusAPIKey: "neb", NebiusModel: "deepseek", JudgeModel: "minimax", FallbackModel: "glm",
		NebiusBaseURL: "http://llm.invalid/v1", ReasoningEffort: "low", ModelMaxTokens: 1234,
		ClaudeModel: "claude-haiku-5-5", ClaudeJudgeModel: "claude-sonnet-5-5", ClaudeFallbackModel: "claude-sonnet-5-5",
		ClaudeEffort: "low",
	}
}

func withClaude() *config.Config {
	cfg := tokenFactory()
	cfg.AnthropicAPIKey = "key"
	cfg.NebiusAPIKey = ""
	return cfg
}

type seen struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	Output    map[string]any `json:"output_config"`
}

// fakeClaude is a Messages API answering per model: an error status, a
// refusal, or one line of text. Every Claude client built in the test talks
// to it.
func fakeClaude(t *testing.T, status map[string]int, refuse ...string) func() []seen {
	t.Helper()
	var mu sync.Mutex
	var reqs []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req seen
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if code := status[req.Model]; code != 0 {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"model: `+req.Model+`"}}`)
			return
		}
		if slices.Contains(refuse, req.Model) {
			_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"`+req.Model+`","content":[],
				"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":""},"usage":{"input_tokens":1,"output_tokens":0}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"`+req.Model+`",
			"content":[{"type":"text","text":"ответ `+req.Model+`"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	claudeOptions = []option.RequestOption{option.WithBaseURL(srv.URL), option.WithMaxRetries(0)}
	t.Cleanup(func() { claudeOptions = nil })
	return func() []seen {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
}

func generate(t *testing.T, m adkmodel.LLM) string {
	t.Helper()
	req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("пиши", genai.RoleUser)}}
	var text string
	for resp, err := range m.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range resp.Content.Parts {
			text += p.Text
		}
	}
	return text
}

// Without ANTHROPIC_API_KEY nothing changes: Token Factory's models, each
// behind the fallback.
func TestTokenFactoryWithoutTheKey(t *testing.T) {
	cfg := tokenFactory()
	gen, judge := Generator(cfg, quiet()), Judge(cfg, quiet())
	if _, ok := gen.(*openaicompat.Fallback); !ok || gen.Name() != "deepseek" {
		t.Errorf("generator %T %s", gen, gen.Name())
	}
	if _, ok := judge.(*openaicompat.Fallback); !ok || judge.Name() != "minimax" {
		t.Errorf("judge %T %s", judge, judge.Name())
	}
	if _, ok := New(cfg, "deepseek").(*openaicompat.Model); !ok {
		t.Error("New is not a Token Factory model")
	}
	if _, ok := Direct(cfg).(*nebius.Client); !ok {
		t.Error("the direct summarizer is not Token Factory's")
	}
}

// With the key every model is Claude's. The judge equals the fallback, so it
// is not wrapped; Haiku is, by Sonnet.
func TestClaudeWithTheKey(t *testing.T) {
	cfg := withClaude()
	gen, judge := Generator(cfg, quiet()), Judge(cfg, quiet())
	if _, ok := gen.(*openaicompat.Fallback); !ok || gen.Name() != "claude-haiku-5-5" {
		t.Errorf("generator %T %s", gen, gen.Name())
	}
	if _, ok := judge.(*claude.Model); !ok || judge.Name() != "claude-sonnet-5-5" {
		t.Errorf("judge %T %s: a fallback equal to the judge must not wrap it", judge, judge.Name())
	}
	if _, ok := Direct(cfg).(*claudesum.Client); !ok {
		t.Error("the direct summarizer is not Claude's")
	}
	cfg.ClaudeFallbackModel = ""
	if gen := Generator(cfg, quiet()); gen.Name() != "claude-haiku-5-5" {
		t.Errorf("generator %s", gen.Name())
	} else if _, ok := gen.(*claude.Model); !ok {
		t.Errorf("without CLAUDE_FALLBACK_MODEL the generator is bare, got %T", gen)
	}
}

func TestClaudeAnswersWithTheGlobalSettings(t *testing.T) {
	sent := fakeClaude(t, nil)
	if got := generate(t, Generator(withClaude(), quiet())); got != "ответ claude-haiku-5-5" {
		t.Errorf("answer %q", got)
	}
	reqs := sent()
	if len(reqs) != 1 || reqs[0].Model != "claude-haiku-5-5" || reqs[0].MaxTokens != 1234 || reqs[0].Output["effort"] != "low" {
		t.Errorf("requests %+v", reqs)
	}
}

// A model missing from the catalogue, or a refusal (Haiku has no server-side
// fallback): the request goes to the fallback, with the same settings and
// its own model id, though ADK names the primary in the request.
func TestClaudeFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status map[string]int
		refuse []string
	}{
		{"missing model", map[string]int{"claude-haiku-5-5": 404}, nil},
		{"overloaded", map[string]int{"claude-haiku-5-5": 529}, nil},
		{"refusal", nil, []string{"claude-haiku-5-5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := fakeClaude(t, tc.status, tc.refuse...)
			if got := generate(t, Generator(withClaude(), quiet())); got != "ответ claude-sonnet-5-5" {
				t.Errorf("answer %q, want the fallback's", got)
			}
			reqs := sent()
			if len(reqs) != 2 || reqs[0].Model != "claude-haiku-5-5" || reqs[1].Model != "claude-sonnet-5-5" ||
				reqs[1].MaxTokens != 1234 || reqs[1].Output["effort"] != "low" {
				t.Errorf("requests %+v", reqs)
			}
		})
	}
}
