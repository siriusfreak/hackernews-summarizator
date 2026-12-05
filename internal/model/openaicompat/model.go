package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"regexp"
	"strings"
	"time"

	"google.golang.org/adk/model"
	"google.golang.org/genai"
)

// DefaultMaxTokens caps the completion budget.
//
// Reasoning models (Kimi K3, DeepSeek R-series, …) spend this same budget on
// hidden reasoning first. With the provider default of 8192 a long Russian
// section burns the entire allowance on reasoning and returns finish_reason
// "length" with an EMPTY content field — which reaches us as "no text". A
// generous budget leaves room for the actual answer.
const DefaultMaxTokens = 16000

type Model struct {
	apiKey    string
	modelID   string
	baseURL   string
	maxTokens int
	// completionTokens sends the budget as max_completion_tokens, which
	// OpenAI's reasoning models require instead of max_tokens.
	completionTokens bool
	reasoningEffort  string
	http             *http.Client
}

type Option func(*Model)

// WithMaxTokens overrides the completion budget.
func WithMaxTokens(n int) Option {
	return func(m *Model) { m.maxTokens = n }
}

// WithMaxCompletionTokens sends the budget as max_completion_tokens instead
// of max_tokens: OpenAI's current models refuse max_tokens, most other
// providers know only max_tokens.
func WithMaxCompletionTokens(on bool) Option {
	return func(m *Model) { m.completionTokens = on }
}

// WithReasoningEffort sets the provider's reasoning_effort ("low"/"medium"/
// "high"). "low" makes reasoning models answer several times faster and keeps
// the token budget for prose; empty omits the field for models that reject it.
func WithReasoningEffort(effort string) Option {
	return func(m *Model) { m.reasoningEffort = effort }
}

func New(apiKey, modelID, baseURL string, opts ...Option) *Model {
	m := &Model{
		apiKey:    apiKey,
		modelID:   modelID,
		baseURL:   baseURL,
		maxTokens: DefaultMaxTokens,
		// Long reasoning generations have been observed past 130s.
		http: &http.Client{Timeout: 300 * time.Second},
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

func (m *Model) Name() string {
	return m.modelID
}

func (m *Model) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		resp, err := m.generate(ctx, req)
		yield(resp, err)
	}
}

// --- OpenAI types ---

type oaiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content,omitempty"`
	// Name carries the function name on a role:"tool" result message. Most models
	// resolve a tool result by tool_call_id alone, but stricter ones (e.g. Kimi K3)
	// reject the message with HTTP 400 unless the tool name is also present.
	Name       string        `json:"name,omitempty"`
	ToolCalls  []oaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	// ReasoningContent is what DeepSeek/Qwen-style reasoning models put their
	// chain-of-thought into. It never reaches users: a final answer drops it,
	// a tool-calling turn keeps it as a thought part only to send it back on
	// the next request, as DeepSeek's thinking mode requires.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	Reasoning        string `json:"reasoning,omitempty"`
}

type oaiToolCall struct {
	ID       string      `json:"id"`
	Type     string      `json:"type"`
	Function oaiFunction `json:"function"`
}

type oaiFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaiTool struct {
	Type     string          `json:"type"`
	Function oaiToolFunction `json:"function"`
}

type oaiToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters,omitempty"`
}

type oaiRequest struct {
	Model           string       `json:"model"`
	Messages        []oaiMessage `json:"messages"`
	Tools           []oaiTool    `json:"tools,omitempty"`
	MaxTokens       int          `json:"max_tokens,omitempty"`
	MaxCompletion   int          `json:"max_completion_tokens,omitempty"`
	ReasoningEffort string       `json:"reasoning_effort,omitempty"`
}

type oaiResponse struct {
	Choices []oaiChoice `json:"choices"`
	Usage   struct {
		CompletionTokens int `json:"completion_tokens"`
		ReasoningTokens  int `json:"reasoning_tokens"`
	} `json:"usage"`
}

type oaiChoice struct {
	Message      oaiMessage `json:"message"`
	FinishReason string     `json:"finish_reason"`
}

func (m *Model) generate(ctx context.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
	messages := convertMessages(req)
	tools := convertTools(req)

	oaiReq := oaiRequest{
		Model:           m.modelID,
		Messages:        messages,
		Tools:           tools,
		MaxTokens:       m.maxTokens,
		ReasoningEffort: m.reasoningEffort,
	}
	if m.completionTokens {
		oaiReq.MaxTokens, oaiReq.MaxCompletion = 0, m.maxTokens
	}

	data, err := json.Marshal(oaiReq)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	const maxRetries = 3
	backoff := 2 * time.Second

	for attempt := range maxRetries {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/chat/completions", bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+m.apiKey)

		resp, err := m.http.Do(httpReq)
		if err != nil {
			return nil, fmt.Errorf("openai-compat request: %w", err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt == maxRetries-1 {
				return nil, fmt.Errorf("openai-compat returned 429 after %d retries", maxRetries)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
			continue
		}

		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("openai-compat returned %d: %s", resp.StatusCode, string(body))
		}

		var oaiResp oaiResponse
		if err := json.NewDecoder(resp.Body).Decode(&oaiResp); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}

		if len(oaiResp.Choices) == 0 {
			return nil, fmt.Errorf("no choices in response")
		}

		choice := oaiResp.Choices[0]

		// A reasoning model that hits the cap before emitting an answer returns
		// finish_reason "length" with empty content. Report that plainly instead
		// of letting callers see an unexplained blank completion.
		if choice.FinishReason == "length" && strings.TrimSpace(choice.Message.Content) == "" &&
			len(choice.Message.ToolCalls) == 0 {
			return nil, fmt.Errorf("openai-compat: model %s exhausted its %d-token budget on reasoning without producing an answer (reasoning_tokens=%d); raise max_tokens or lower reasoning_effort",
				m.modelID, m.maxTokens, oaiResp.Usage.ReasoningTokens)
		}

		return convertResponse(choice), nil
	}

	return nil, fmt.Errorf("openai-compat: exhausted retries")
}

func convertMessages(req *model.LLMRequest) []oaiMessage {
	var msgs []oaiMessage

	// System instruction
	if req.Config != nil && req.Config.SystemInstruction != nil {
		text := extractText(req.Config.SystemInstruction)
		if text != "" {
			msgs = append(msgs, oaiMessage{Role: "system", Content: text})
		}
	}

	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		role := c.Role
		if role == "model" {
			role = "assistant"
		}

		// reasoning is a thought part kept from a tool-calling answer: it goes
		// back on the assistant message with the calls, which DeepSeek's
		// thinking mode requires (a 400 otherwise), and never as text.
		var reasoning string
		for _, p := range c.Parts {
			if p.Thought {
				reasoning += p.Text
				continue
			}
			if p.Text != "" {
				msgs = append(msgs, oaiMessage{Role: role, Content: p.Text})
			}
			if p.FunctionCall != nil {
				argsJSON, _ := json.Marshal(p.FunctionCall.Args)
				msgs = append(msgs, oaiMessage{
					Role:             "assistant",
					ReasoningContent: reasoning,
					ToolCalls: []oaiToolCall{{
						ID:   p.FunctionCall.ID,
						Type: "function",
						Function: oaiFunction{
							Name:      p.FunctionCall.Name,
							Arguments: string(argsJSON),
						},
					}},
				})
				reasoning = ""
			}
			if p.FunctionResponse != nil {
				respJSON, _ := json.Marshal(p.FunctionResponse.Response)
				msgs = append(msgs, oaiMessage{
					Role:       "tool",
					Content:    string(respJSON),
					Name:       p.FunctionResponse.Name,
					ToolCallID: p.FunctionResponse.ID,
				})
			}
		}
	}

	return msgs
}

func convertTools(req *model.LLMRequest) []oaiTool {
	if req.Config == nil {
		return nil
	}
	var tools []oaiTool
	for _, t := range req.Config.Tools {
		if t == nil || t.FunctionDeclarations == nil {
			continue
		}
		for _, fd := range t.FunctionDeclarations {
			params := schemaToMap(fd.Parameters)
			tools = append(tools, oaiTool{
				Type: "function",
				Function: oaiToolFunction{
					Name:        fd.Name,
					Description: fd.Description,
					Parameters:  params,
				},
			})
		}
	}
	return tools
}

func schemaToMap(s *genai.Schema) map[string]any {
	if s == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	result := map[string]any{}

	switch s.Type {
	case genai.TypeObject:
		result["type"] = "object"
	case genai.TypeArray:
		result["type"] = "array"
	case genai.TypeString:
		result["type"] = "string"
	case genai.TypeNumber:
		result["type"] = "number"
	case genai.TypeInteger:
		result["type"] = "integer"
	case genai.TypeBoolean:
		result["type"] = "boolean"
	}

	if s.Description != "" {
		result["description"] = s.Description
	}
	if len(s.Required) > 0 {
		result["required"] = s.Required
	}
	if s.Properties != nil {
		props := map[string]any{}
		for k, v := range s.Properties {
			props[k] = schemaToMap(v)
		}
		result["properties"] = props
	}
	if s.Items != nil {
		result["items"] = schemaToMap(s.Items)
	}
	if len(s.Enum) > 0 {
		result["enum"] = s.Enum
	}

	return result
}

func convertResponse(choice oaiChoice) *model.LLMResponse {
	content := &genai.Content{Role: "model"}

	if len(choice.Message.ToolCalls) > 0 {
		// Kept as a thought for the next request only (convertMessages): the
		// agent never shows thought parts.
		if r := strings.TrimSpace(choice.Message.ReasoningContent); r != "" {
			content.Parts = append(content.Parts, &genai.Part{Text: r, Thought: true})
		}
		for _, tc := range choice.Message.ToolCalls {
			var args map[string]any
			json.Unmarshal([]byte(tc.Function.Arguments), &args)
			content.Parts = append(content.Parts, &genai.Part{
				FunctionCall: &genai.FunctionCall{
					ID:   tc.ID,
					Name: tc.Function.Name,
					Args: args,
				},
			})
		}
	} else {
		// Strip any inline reasoning blocks that some models emit inside `content`
		// (DeepSeek-style <think>…</think>, generic <reasoning>…</reasoning>).
		// The separate reasoning_content/reasoning JSON fields are already ignored
		// at the struct level — we never copy them onto the genai.Part.
		text := stripReasoningTags(choice.Message.Content)
		content.Parts = append(content.Parts, &genai.Part{
			Text: text,
		})
	}

	resp := &model.LLMResponse{
		Content:      content,
		TurnComplete: true,
	}

	switch choice.FinishReason {
	case "stop":
		resp.FinishReason = genai.FinishReasonStop
	case "tool_calls":
		resp.FinishReason = genai.FinishReasonStop
	}

	return resp
}

// thinkRE / reasoningRE strip well-known reasoning tag pairs. (?s) makes "."
// match newlines, (?i) is case-insensitive. We use non-greedy `.*?` so multiple
// blocks in one message are each stripped independently.
var (
	thinkRE     = regexp.MustCompile(`(?si)<think>.*?</think>`)
	reasoningRE = regexp.MustCompile(`(?si)<reasoning>.*?</reasoning>`)
)

func stripReasoningTags(s string) string {
	s = thinkRE.ReplaceAllString(s, "")
	s = reasoningRE.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func extractText(c *genai.Content) string {
	if c == nil {
		return ""
	}
	var texts []string
	for _, p := range c.Parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	if len(texts) == 0 {
		return ""
	}
	return texts[0]
}
