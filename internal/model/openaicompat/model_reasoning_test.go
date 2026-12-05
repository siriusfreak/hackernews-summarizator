package openaicompat

import (
	"testing"

	"google.golang.org/adk/model"
	"google.golang.org/genai"
)

// A tool-calling answer keeps its reasoning as a thought, sent back on the
// assistant message with the calls (DeepSeek's thinking mode requires it)
// and never as text; a final answer drops it.
func TestReasoningRoundTrip(t *testing.T) {
	var call oaiChoice
	call.Message.ReasoningContent = "I should search."
	call.Message.ToolCalls = []oaiToolCall{{ID: "c1", Type: "function", Function: oaiFunction{Name: "search", Arguments: `{"q":"x"}`}}}
	resp := convertResponse(call)
	if p := resp.Content.Parts[0]; !p.Thought || p.Text != "I should search." {
		t.Fatalf("first part = %+v, want the reasoning as a thought", p)
	}

	msgs := convertMessages(&model.LLMRequest{Contents: []*genai.Content{
		genai.NewContentFromText("question", genai.RoleUser),
		resp.Content,
		{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "search", Response: map[string]any{"r": 1}}}}},
	}})
	if len(msgs) != 3 {
		t.Fatalf("messages = %+v", msgs)
	}
	if m := msgs[1]; m.Role != "assistant" || m.ReasoningContent != "I should search." || m.Content != "" || len(m.ToolCalls) != 1 {
		t.Errorf("assistant message = %+v", m)
	}

	var final oaiChoice
	final.Message.ReasoningContent = "secret"
	final.Message.Content = "answer"
	if parts := convertResponse(final).Content.Parts; len(parts) != 1 || parts[0].Text != "answer" {
		t.Errorf("final parts = %+v", parts)
	}
}
