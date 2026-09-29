package pipeline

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
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/config"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig(baseURL string) *config.Config {
	return &config.Config{
		NebiusAPIKey:           "test-key",
		NebiusModel:            "writer-model",
		FallbackModel:          "fallback-model",
		NebiusBaseURL:          baseURL,
		ReasoningEffort:        "low",
		PodcastReasoningEffort: "none",
		ModelMaxTokens:         1234,
		SummaryLanguage:        "Russian",
		DigestLocation:         time.UTC,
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
	cfg.FallbackModel = ""
	if _, err := generate(WriterLLM(cfg, quiet())); err == nil {
		t.Error("a missing writer model with no fallback answered")
	}
	want := []seenRequest{{Model: "writer-model", MaxTokens: 1234, ReasoningEffort: "none"}}
	if got := seen(); !slices.Equal(got, want) {
		t.Errorf("requests %+v, want only the primary %+v", got, want)
	}
}

func TestBuild(t *testing.T) {
	cfg := testConfig("http://llm.invalid/v1")
	p := Build(cfg, nil, quiet())
	if p.Writer == nil || p.Renderer == nil || !p.WhisperQA {
		t.Errorf("pipeline %+v", p)
	}
	if p.Show.Name != "Дайджест Хакер Ньюс" || p.Show.Hosts[0].Name != "Марина" || p.Show.Hosts[0].Voice != "vivian" ||
		p.Show.Hosts[1].Name != "Олег" || p.Show.Hosts[1].Voice != "aiden" {
		t.Errorf("show %+v", p.Show)
	}
	cfg.WhisperBaseURL = ""
	if Build(cfg, nil, quiet()).WhisperQA {
		t.Error("whisper QA on without WHISPER_BASE_URL")
	}
}
