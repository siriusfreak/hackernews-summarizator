package pipeline

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/tts"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig(baseURL string) *config.Config {
	return &config.Config{
		OpenAIAPIKey:           "test-key",
		OpenAIModel:            "writer-model",
		OpenAIFallbackModel:    "fallback-model",
		OpenAIBaseURL:          baseURL,
		ReasoningEffort:        "low",
		PodcastReasoningEffort: "none",
		ModelMaxTokens:         1234,
		SummaryLanguage:        "Russian",
		DigestLocation:         time.UTC,
		TTSProfile:             "de",
		TTSBaseURL:             "http://tts.invalid/v1",
		TTSLanguage:            "Russian",
		WhisperBaseURL:         "http://whisper.invalid/v1",
		WhisperModel:           "whisper-model",
		PodcastVoices:          [2]string{"vivian", "aiden"},
		PodcastHosts:           [2]string{"Марина", "Олег"},
		PodcastShowName:        "Дайджест Хакер Ньюс",
	}
}

type seenRequest struct {
	Model           string `json:"model"`
	MaxTokens       int    `json:"max_tokens"`
	ReasoningEffort string `json:"reasoning_effort"`
}

// fakeLLM answers every chat completion with one line, except for the models
// in missing, which get the 404 a model dropped from the catalogue gets. It
// records every request it sees.
func fakeLLM(t *testing.T, missing ...string) (url string, seen func() []seenRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req seenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		if slices.Contains(missing, req.Model) {
			http.Error(w, `{"error":{"message":"model not found"}}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"A: Привет."},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
}

func generate(llm adkmodel.LLM) (string, error) {
	req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("напиши", genai.RoleUser)}}
	var text string
	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if err != nil {
			return text, err
		}
		text += resp.Content.Parts[0].Text
	}
	return text, nil
}

// The primary writes with the podcast effort ("none"); the fallback keeps the
// global one ("low"), because GLM-5.3 on "none" answers with its reasoning
// and draft dialogues instead of the script.
func TestWriterLLMFallbackKeepsTheGlobalEffort(t *testing.T) {
	url, seen := fakeLLM(t, "writer-model")
	text, err := generate(WriterLLM(testConfig(url), quiet()))
	if err != nil {
		t.Fatal(err)
	}
	if text != "A: Привет." {
		t.Errorf("answer %q", text)
	}
	got := seen()
	want := []seenRequest{
		{Model: "writer-model", MaxTokens: 1234, ReasoningEffort: "none"},
		{Model: "fallback-model", MaxTokens: 1234, ReasoningEffort: "low"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests\n got %+v\nwant %+v (primary on the podcast effort, then fallback on the global one)", got, want)
	}
}

func TestWriterLLMPrimaryAnswersWithoutTheFallback(t *testing.T) {
	url, seen := fakeLLM(t)
	if _, err := generate(WriterLLM(testConfig(url), quiet())); err != nil {
		t.Fatal(err)
	}
	want := []seenRequest{{Model: "writer-model", MaxTokens: 1234, ReasoningEffort: "none"}}
	if got := seen(); !slices.Equal(got, want) {
		t.Errorf("requests %+v, want %+v", got, want)
	}
}

func TestWriterLLMWithoutFallbackModel(t *testing.T) {
	url, seen := fakeLLM(t, "writer-model")
	cfg := testConfig(url)
	cfg.OpenAIFallbackModel = ""
	if _, err := generate(WriterLLM(cfg, quiet())); err == nil {
		t.Error("a missing writer model with no fallback answered")
	}
	want := []seenRequest{{Model: "writer-model", MaxTokens: 1234, ReasoningEffort: "none"}}
	if got := seen(); !slices.Equal(got, want) {
		t.Errorf("requests %+v, want only the primary %+v", got, want)
	}
}

// On Claude the writer is the digest's model with its fallback, on
// CLAUDE_EFFORT: there is no "none" to give it.
func TestWriterLLMOnClaude(t *testing.T) {
	url, seen := fakeLLM(t)
	cfg := testConfig(url)
	cfg.LLMProvider, cfg.AnthropicAPIKey, cfg.OpenAIAPIKey = config.ProviderAnthropic, "sk-ant", ""
	cfg.ClaudeModel, cfg.ClaudeFallbackModel, cfg.ClaudeEffort = "claude-haiku-5-5", "claude-sonnet-5-5", "low"
	if got := WriterLLM(cfg, quiet()).Name(); got != "claude-haiku-5-5" {
		t.Errorf("writer %q", got)
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("the OpenAI-compatible endpoint got requests: %+v", got)
	}
}

func TestBuild(t *testing.T) {
	cfg := testConfig("http://llm.invalid/v1")
	p, err := Build(cfg, nil, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if p.Writer == nil || p.Renderer == nil || !p.WhisperQA || p.Renderer.QA().Name() != "de" {
		t.Errorf("pipeline %+v", p)
	}
	// The respelling is the Russian model's: the German one was measured
	// worse with a stress mark in the text.
	if got := p.Renderer.RequestText("Новая модель."); got != "Новая модель." {
		t.Errorf("request text %q", got)
	}
	if p.Show.Name != "Дайджест Хакер Ньюс" || p.Show.Hosts[0].Name != "Марина" || p.Show.Hosts[0].Voice != tts.ServerVoice("vivian") ||
		p.Show.Hosts[1].Name != "Олег" || p.Show.Hosts[1].Voice != tts.ServerVoice("aiden") {
		t.Errorf("show %+v", p.Show)
	}
	cfg.WhisperBaseURL = ""
	if p, err := Build(cfg, nil, quiet()); err != nil || p.WhisperQA {
		t.Errorf("whisper QA on without WHISPER_BASE_URL (err %v)", err)
	}
}

// The Russian model: its QA profile, the preset voice for host A and the
// embedded reference for host B.
func TestBuildRussian(t *testing.T) {
	cfg := testConfig("http://llm.invalid/v1")
	cfg.TTSProfile = "ru"
	cfg.PodcastVoices = [2]string{"albus865", "ref:ruls-2826"}
	p, err := Build(cfg, nil, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if p.Renderer.QA().Name() != podcast.ProfileRussian {
		t.Errorf("QA profile %q", p.Renderer.QA().Name())
	}
	if got := p.Renderer.RequestText("Новая модель."); got != "Новая модэ́ль." {
		t.Errorf("request text %q: the Russian model is sent «модэ́ль»", got)
	}
	a, b := p.Show.Hosts[0].Voice, p.Show.Hosts[1].Voice
	if a != tts.ServerVoice("albus865") || b.Ref == nil || b.Name != "ref:ruls-2826" || !strings.HasPrefix(b.Ref.Text(), "Но кто ж она") {
		t.Errorf("voices %v (ref %v), %v (ref %v)", a, a.Ref != nil, b, b.Ref != nil)
	}
}

// Every profile config accepts has QA thresholds.
func TestBuildEveryConfigProfile(t *testing.T) {
	for _, name := range []string{config.TTSProfileRussian, config.TTSProfileGerman} {
		if _, err := podcast.QAProfileFor(name); err != nil {
			t.Errorf("config profile %q: %v", name, err)
		}
	}
}

func TestBuildRejectsBadConfig(t *testing.T) {
	cases := []struct {
		name    string
		edit    func(*config.Config)
		wantErr string
	}{
		{"unknown reference", func(c *config.Config) { c.PodcastVoices[1] = "ref:nobody" }, "ruls-2826"},
		{"unknown profile", func(c *config.Config) { c.TTSProfile = "fr" }, "fr"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig("http://llm.invalid/v1")
			tc.edit(cfg)
			if _, err := Build(cfg, nil, quiet()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}
