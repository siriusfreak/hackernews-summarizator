package pipeline

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

func TestWriterLLMUsesThePodcastEffortAndTheFallback(t *testing.T) {
	var mu sync.Mutex
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req seenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		if req.Model == "writer-model" {
			http.Error(w, `{"error":{"message":"model not found"}}`, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"A: Привет."},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	llm := WriterLLM(testConfig(srv.URL), quiet())
	req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("напиши", genai.RoleUser)}}
	var text string
	for resp, err := range llm.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		text += resp.Content.Parts[0].Text
	}
	if text != "A: Привет." {
		t.Errorf("answer %q", text)
	}
	if len(seen) != 2 {
		t.Fatalf("requests %+v, want primary then fallback", seen)
	}
	for i, want := range []string{"writer-model", "fallback-model"} {
		if seen[i].Model != want || seen[i].ReasoningEffort != "none" || seen[i].MaxTokens != 1234 {
			t.Errorf("request %d = %+v, want model %s with effort none", i, seen[i], want)
		}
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
