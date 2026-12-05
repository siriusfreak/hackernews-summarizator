package openaicompat

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/adk/model"
	"google.golang.org/genai"
)

type fakeLLM struct {
	name   string
	text   string
	finish genai.FinishReason
	err    error
	calls  int
}

func (f *fakeLLM) Name() string { return f.name }

func (f *fakeLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		f.calls++
		if f.err != nil {
			yield(nil, f.err)
			return
		}
		yield(&model.LLMResponse{
			Content:      &genai.Content{Role: "model", Parts: []*genai.Part{{Text: f.text}}},
			FinishReason: f.finish,
		}, nil)
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func run(t *testing.T, m model.LLM) (string, error) {
	t.Helper()
	var text string
	for resp, err := range m.GenerateContent(context.Background(), &model.LLMRequest{}, false) {
		if err != nil {
			return text, err
		}
		if resp != nil && resp.Content != nil {
			for _, p := range resp.Content.Parts {
				text += p.Text
			}
		}
	}
	return text, nil
}

func TestFallbackNotUsedWhenPrimaryAnswers(t *testing.T) {
	primary := &fakeLLM{name: "kimi", text: "ответ"}
	backup := &fakeLLM{name: "glm", text: "запасной"}

	got, err := run(t, NewFallback(primary, backup, quietLogger()))

	if err != nil || got != "ответ" {
		t.Fatalf("got %q, err %v", got, err)
	}
	if backup.calls != 0 {
		t.Errorf("fallback must stay untouched, called %d times", backup.calls)
	}
}

func TestFallbackUsedWhenPrimaryErrors(t *testing.T) {
	primary := &fakeLLM{name: "kimi", err: errors.New("openai-compat returned 404: model not found")}
	backup := &fakeLLM{name: "glm", text: "запасной"}

	got, err := run(t, NewFallback(primary, backup, quietLogger()))

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "запасной" {
		t.Errorf("got %q, want the fallback answer", got)
	}
}

// A 200 with empty content is the shape a reasoning model returns when it burns
// its budget on hidden thinking — just as unusable as an error.
func TestFallbackUsedWhenPrimaryReturnsNothing(t *testing.T) {
	primary := &fakeLLM{name: "kimi", text: ""}
	backup := &fakeLLM{name: "glm", text: "запасной"}

	got, err := run(t, NewFallback(primary, backup, quietLogger()))

	if err != nil || got != "запасной" {
		t.Fatalf("got %q, err %v", got, err)
	}
	if backup.calls != 1 {
		t.Errorf("fallback calls = %d, want 1", backup.calls)
	}
}

// A refusal is no answer even with some text before it: Claude Haiku has no
// server-side fallback, so the fallback model gets the request here.
func TestFallbackUsedWhenPrimaryRefuses(t *testing.T) {
	primary := &fakeLLM{name: "claude-haiku-5-5", text: "Начну с", finish: genai.FinishReasonSafety}
	backup := &fakeLLM{name: "claude-sonnet-5-5", text: "запасной"}

	got, err := run(t, NewFallback(primary, backup, quietLogger()))

	if err != nil || got != "запасной" {
		t.Fatalf("got %q, err %v", got, err)
	}
	if backup.calls != 1 {
		t.Errorf("fallback calls = %d, want 1", backup.calls)
	}
}

func TestFallbackReportsBothFailures(t *testing.T) {
	primary := &fakeLLM{name: "kimi", err: errors.New("primary down")}
	backup := &fakeLLM{name: "glm", err: errors.New("backup down")}

	_, err := run(t, NewFallback(primary, backup, quietLogger()))

	if err == nil {
		t.Fatal("want an error when both models fail")
	}
	for _, want := range []string{"primary down", "backup down"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// Our own shutdown must not spend a second model call.
func TestNoFallbackOnCancelledContext(t *testing.T) {
	primary := &fakeLLM{name: "kimi", err: context.Canceled}
	backup := &fakeLLM{name: "glm", text: "запасной"}
	wrapped := NewFallback(primary, backup, quietLogger())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range wrapped.GenerateContent(ctx, &model.LLMRequest{}, false) {
	}

	if backup.calls != 0 {
		t.Errorf("fallback called %d times during shutdown", backup.calls)
	}
}

func TestNoWrapperWhenFallbackEqualsPrimary(t *testing.T) {
	primary := &fakeLLM{name: "glm", text: "x"}
	if got := NewFallback(primary, &fakeLLM{name: "glm"}, quietLogger()); got != model.LLM(primary) {
		t.Error("wrapping a model with itself must be a no-op")
	}
	if got := NewFallback(primary, nil, quietLogger()); got != model.LLM(primary) {
		t.Error("nil fallback must return the primary unchanged")
	}
}
