// Package claude is an ADK model.LLM over the Claude Messages API (the
// official Go SDK). It stands next to openaicompat: the service uses it when
// LLM_PROVIDER is anthropic, an OpenAI-compatible provider otherwise.
//
// An agent turn is a loop of requests: the model calls tools, the runner
// appends their results and asks again. Claude returns reasoning (thinking)
// blocks next to the calls, signed, and they have to go back unchanged — but
// only while everything sent before them is unchanged too. They are replayed
// within the current turn (after the last user text) and stripped from earlier
// ones, which the API allows. If the API still rejects a signature, the request
// is repeated once without any reasoning: the model simply plans again.
//
// In genai a reasoning block is a Part{Thought: true}: its text (usually empty:
// the API omits it by default) in Text, its signature in ThoughtSignature. A
// redacted block carries redactedPrefix in front of its data.
//
// What Claude 5.5 models reject is never sent: temperature, top_p and top_k
// (depth is output_config.effort), thinking (left unset, adaptive by
// default), a forced tool_choice, and a history ending with an assistant turn
// (a prefill).
package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"google.golang.org/adk/model"
	"google.golang.org/genai"
)

// DefaultMaxTokens caps the answer, reasoning included, when no budget is
// configured. It is also the largest budget sent without streaming.
const DefaultMaxTokens = 16000

// streamAbove is the max_tokens past which the request streams. The SDK
// refuses a plain request it expects to run past 10 minutes (~21k tokens);
// a stream has no such limit, so a large budget is read as events and
// accumulated into one message.
const streamAbove = DefaultMaxTokens

// streamTimeout bounds one streamed attempt: the time the SDK itself allows
// for a 128k-token answer.
const streamTimeout = time.Hour

// redactedPrefix tells a redacted reasoning block from a plain one in
// ThoughtSignature.
const redactedPrefix = "redacted:"

// Efforts are the values output_config.effort accepts.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

type Model struct {
	name       string
	effort     anthropic.OutputConfigEffort
	maxTokens  int64
	clientOpts []option.RequestOption
	client     anthropic.Client
}

type Option func(*Model)

// WithEffort sets output_config.effort (one of Efforts); empty leaves the
// model's default.
func WithEffort(effort string) Option {
	return func(m *Model) { m.effort = anthropic.OutputConfigEffort(effort) }
}

// WithMaxTokens overrides the answer budget. Past DefaultMaxTokens the
// request streams.
func WithMaxTokens(n int) Option {
	return func(m *Model) {
		if n > 0 {
			m.maxTokens = int64(n)
		}
	}
}

// WithRequestOptions passes options to the SDK client (tests point it at a
// fake API with option.WithBaseURL).
func WithRequestOptions(opts ...option.RequestOption) Option {
	return func(m *Model) { m.clientOpts = append(m.clientOpts, opts...) }
}

// New builds the model. The client reads nothing from the environment: the key
// is the one passed in, so a profile or ANTHROPIC_* variable on a developer's
// machine cannot change where requests go. The SDK retries 408, 409, 429, 5xx
// and connection errors twice with backoff.
func New(apiKey, modelID string, opts ...Option) *Model {
	m := &Model{name: modelID, maxTokens: DefaultMaxTokens}
	for _, o := range opts {
		o(m)
	}
	m.client = anthropic.NewClient(append([]option.RequestOption{
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(apiKey),
	}, m.clientOpts...)...)
	return m
}

func (m *Model) Name() string { return m.name }

// GenerateContent answers with one final response; stream is ignored, as in
// openaicompat (nothing in the service streams to a reader). The model is
// always m's own: ADK sets req.Model to the agent's model name, which behind
// openaicompat.Fallback is the primary's even when this is the fallback.
func (m *Model) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		params, err := m.params(req)
		if err != nil {
			yield(nil, err)
			return
		}
		msg, err := m.send(ctx, params)
		if isThinkingBindingError(err) {
			params.Messages = withoutThinking(params.Messages)
			msg, err = m.send(ctx, params)
		}
		if err != nil {
			yield(nil, fmt.Errorf("claude %s: %w", m.name, err))
			return
		}
		yield(m.response(msg, params.MaxTokens))
	}
}

// send makes one request, streamed when the budget is too large for a plain
// one. An API error on a stream arrives before the first event, so the caller
// can retry it like a plain one.
func (m *Model) send(ctx context.Context, params anthropic.MessageNewParams) (*anthropic.Message, error) {
	if params.MaxTokens <= streamAbove {
		return m.client.Messages.New(ctx, params)
	}
	s := m.client.Messages.NewStreaming(ctx, params, option.WithRequestTimeout(streamTimeout))
	defer s.Close()
	var msg anthropic.Message
	for s.Next() {
		if err := msg.Accumulate(s.Current()); err != nil {
			return nil, err
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return &msg, nil
}

// isThinkingBindingError reports an API refusal of a reasoning block's
// signature: something sent before it changed.
func isThinkingBindingError(err error) bool {
	var apiErr *anthropic.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == 400 && strings.Contains(apiErr.Error(), "signature")
}

// params turns the ADK request into a Messages API request.
func (m *Model) params(req *model.LLMRequest) (anthropic.MessageNewParams, error) {
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(m.name),
		MaxTokens: m.maxTokens,
		Messages:  toMessages(req.Contents),
		// Cache up to the last block: inside an agent turn every request
		// repeats the previous one and adds to it.
		CacheControl: anthropic.NewCacheControlEphemeralParam(),
	}
	if m.effort != "" {
		p.OutputConfig.Effort = m.effort
	}
	cfg := req.Config
	if cfg == nil {
		return p, nil
	}
	if cfg.MaxOutputTokens > 0 {
		p.MaxTokens = int64(cfg.MaxOutputTokens)
	}
	if cfg.SystemInstruction != nil {
		for _, part := range cfg.SystemInstruction.Parts {
			if part != nil && !part.Thought && part.Text != "" {
				p.System = append(p.System, anthropic.TextBlockParam{Text: part.Text})
			}
		}
	}
	tools, err := toTools(cfg.Tools)
	if err != nil {
		return p, err
	}
	p.Tools = tools
	schema, err := responseSchema(cfg)
	if err != nil {
		return p, err
	}
	if schema != nil {
		p.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: schema}
	}
	return p, nil
}

// responseSchema is the JSON schema a caller asked the answer to follow
// (ResponseJsonSchema, or a genai.Schema with its upper-case types lowered),
// sent as structured output: the reply is then that JSON and nothing else.
// Without it the judges' "only JSON" prompt was not enough — Sonnet 5.5
// sometimes added second thoughts after the object.
func responseSchema(cfg *genai.GenerateContentConfig) (map[string]any, error) {
	var src any = cfg.ResponseJsonSchema
	if cfg.ResponseSchema != nil {
		src = cfg.ResponseSchema
	}
	if src == nil {
		return nil, nil
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("response schema: %w", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("response schema: %w", err)
	}
	if cfg.ResponseSchema != nil {
		lowerTypes(schema)
	}
	return schema, nil
}

// toMessages builds the history. ADK puts tool results into user contents,
// sometimes one per call: neighbouring messages of one role are merged, and
// tool results lead their user message, as the API requires. Reasoning is kept
// only after the last user text.
func toMessages(contents []*genai.Content) []anthropic.MessageParam {
	turnStart := 0
	for i, c := range contents {
		if c != nil && c.Role != genai.RoleModel && hasText(c.Parts) {
			turnStart = i
		}
	}

	ids := &callIDs{}
	var msgs []anthropic.MessageParam
	add := func(role anthropic.MessageParamRole, blocks []anthropic.ContentBlockParamUnion) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
			return
		}
		msgs = append(msgs, anthropic.MessageParam{Role: role, Content: blocks})
	}

	for i, c := range contents {
		if c == nil {
			continue
		}
		if c.Role == genai.RoleModel {
			add(anthropic.MessageParamRoleAssistant, assistantBlocks(c.Parts, i > turnStart, ids))
			continue
		}
		var results, rest []anthropic.ContentBlockParamUnion
		for _, p := range c.Parts {
			switch {
			case p == nil || p.Thought:
			case p.FunctionResponse != nil:
				out, _ := json.Marshal(p.FunctionResponse.Response)
				results = append(results, anthropic.NewToolResultBlock(ids.result(p.FunctionResponse), string(out), false))
			case p.InlineData != nil:
				if b, ok := mediaBlock(p.InlineData); ok {
					rest = append(rest, b)
				}
			case p.Text != "":
				rest = append(rest, anthropic.NewTextBlock(p.Text))
			}
		}
		// Tool results go first, into the message right after the calls: if
		// the previous user content is already merged there, they join it.
		add(anthropic.MessageParamRoleUser, append(results, rest...))
	}
	msgs = answerOrphanCalls(msgs)
	// A history ending with the model would be a prefill, which Claude 5.5
	// models reject. ADK does not send one, but an extra line beats a 400.
	if n := len(msgs); n > 0 && msgs[n-1].Role == anthropic.MessageParamRoleAssistant {
		msgs = append(msgs, anthropic.NewUserMessage(anthropic.NewTextBlock("Continue.")))
	}
	return msgs
}

// notExecuted is the result given to a call that never ran.
const notExecuted = `{"error":"not executed: the tool call limit was reached"}`

// answerOrphanCalls gives every tool_use a tool_result in the next message.
// The summarizer cancels a run at MAX_TOOL_CALLS right after the call event
// has been stored in the session, then asks for the summary in the same
// session; OpenAI-compatible providers tolerated the dangling call, Claude answers 400.
func answerOrphanCalls(msgs []anthropic.MessageParam) []anthropic.MessageParam {
	for i := 0; i < len(msgs); i++ {
		if msgs[i].Role != anthropic.MessageParamRoleAssistant {
			continue
		}
		var calls []string
		for _, b := range msgs[i].Content {
			if b.OfToolUse != nil {
				calls = append(calls, b.OfToolUse.ID)
			}
		}
		if len(calls) == 0 {
			continue
		}
		if i+1 == len(msgs) {
			msgs = append(msgs, anthropic.MessageParam{Role: anthropic.MessageParamRoleUser})
		}
		next := &msgs[i+1]
		answered := map[string]bool{}
		split := 0
		for split < len(next.Content) && next.Content[split].OfToolResult != nil {
			answered[next.Content[split].OfToolResult.ToolUseID] = true
			split++
		}
		var missing []anthropic.ContentBlockParamUnion
		for _, id := range calls {
			if !answered[id] {
				missing = append(missing, anthropic.NewToolResultBlock(id, notExecuted, true))
			}
		}
		if len(missing) > 0 {
			next.Content = slices.Concat(next.Content[:split], missing, next.Content[split:])
		}
	}
	return msgs
}

// assistantBlocks turns a model content into blocks. keepThinking marks a
// content of the current turn: its reasoning goes back as is.
func assistantBlocks(parts []*genai.Part, keepThinking bool, ids *callIDs) []anthropic.ContentBlockParamUnion {
	var blocks []anthropic.ContentBlockParamUnion
	substantive := false
	for _, p := range parts {
		switch {
		case p == nil:
		case p.Thought:
			if !keepThinking || len(p.ThoughtSignature) == 0 {
				continue
			}
			sig := string(p.ThoughtSignature)
			if data, ok := strings.CutPrefix(sig, redactedPrefix); ok {
				blocks = append(blocks, anthropic.NewRedactedThinkingBlock(data))
			} else {
				blocks = append(blocks, anthropic.NewThinkingBlock(sig, p.Text))
			}
		case p.FunctionCall != nil:
			args := p.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			blocks = append(blocks, anthropic.NewToolUseBlock(ids.call(p.FunctionCall), args, p.FunctionCall.Name))
			substantive = true
		case p.Text != "":
			blocks = append(blocks, anthropic.NewTextBlock(p.Text))
			substantive = true
		}
	}
	// A content of reasoning alone has nothing to answer to.
	if !substantive {
		return nil
	}
	return blocks
}

// callIDs fills in ids of calls that have none and finds them by name for
// the results: the API requires every tool_result to point at its tool_use.
type callIDs struct {
	n       int
	pending map[string][]string
}

func (c *callIDs) call(fc *genai.FunctionCall) string {
	if fc.ID != "" {
		return fc.ID
	}
	c.n++
	id := fmt.Sprintf("toolu_adk_%d", c.n)
	if c.pending == nil {
		c.pending = map[string][]string{}
	}
	c.pending[fc.Name] = append(c.pending[fc.Name], id)
	return id
}

func (c *callIDs) result(fr *genai.FunctionResponse) string {
	if fr.ID != "" {
		return fr.ID
	}
	if q := c.pending[fr.Name]; len(q) > 0 {
		c.pending[fr.Name] = q[1:]
		return q[0]
	}
	return "toolu_adk_orphan"
}

// mediaBlock is an image or a PDF from InlineData; the API takes no other type.
func mediaBlock(b *genai.Blob) (anthropic.ContentBlockParamUnion, bool) {
	data := base64.StdEncoding.EncodeToString(b.Data)
	switch b.MIMEType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return anthropic.NewImageBlockBase64(b.MIMEType, data), true
	case "application/pdf":
		return anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{Data: data}), true
	}
	return anthropic.ContentBlockParamUnion{}, false
}

// withoutThinking drops every reasoning block: the retry after the API
// rejected their signatures.
func withoutThinking(msgs []anthropic.MessageParam) []anthropic.MessageParam {
	out := make([]anthropic.MessageParam, 0, len(msgs))
	for _, m := range msgs {
		m.Content = slices.DeleteFunc(slices.Clone(m.Content), func(b anthropic.ContentBlockParamUnion) bool {
			return b.OfThinking != nil || b.OfRedactedThinking != nil
		})
		if len(m.Content) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// toTools turns ADK function declarations into tools with their full JSON
// schema. The cache breakpoint goes on the last tool: the tool set is the
// same on every request, the prompt after it is not.
func toTools(tools []*genai.Tool) ([]anthropic.ToolUnionParam, error) {
	var out []anthropic.ToolUnionParam
	for _, t := range tools {
		if t == nil {
			continue
		}
		for _, fn := range t.FunctionDeclarations {
			if fn == nil {
				continue
			}
			schema, err := parameters(fn)
			if err != nil {
				return nil, fmt.Errorf("tool %s: %w", fn.Name, err)
			}
			tool := anthropic.ToolParam{Name: fn.Name, InputSchema: inputSchema(schema)}
			if fn.Description != "" {
				tool.Description = anthropic.String(fn.Description)
			}
			out = append(out, anthropic.ToolUnionParam{OfTool: &tool})
		}
	}
	if n := len(out); n > 0 {
		out[n-1].OfTool.CacheControl = anthropic.NewCacheControlEphemeralParam()
	}
	return out, nil
}

// parameters is a declaration's JSON schema: ADK function tools carry
// ParametersJsonSchema, a genai.Schema needs its upper-case type names
// lowered.
func parameters(fn *genai.FunctionDeclaration) (map[string]any, error) {
	var src any = fn.ParametersJsonSchema
	if fn.Parameters != nil {
		src = fn.Parameters
	}
	schema := map[string]any{}
	if src != nil {
		raw, err := json.Marshal(src)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, err
		}
		if fn.Parameters != nil {
			lowerTypes(schema)
		}
	}
	if schema == nil {
		schema = map[string]any{}
	}
	if _, ok := schema["properties"]; !ok {
		schema["properties"] = map[string]any{}
	}
	return schema, nil
}

func lowerTypes(v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, val := range v {
			if s, ok := val.(string); ok && k == "type" {
				v[k] = strings.ToLower(s)
				continue
			}
			lowerTypes(val)
		}
	case []any:
		for _, val := range v {
			lowerTypes(val)
		}
	}
}

// inputSchema lays a JSON schema out on the SDK's fields; everything besides
// properties and required ($defs, additionalProperties, …) goes as is. The
// type is always "object".
func inputSchema(schema map[string]any) anthropic.ToolInputSchemaParam {
	s := anthropic.ToolInputSchemaParam{Properties: schema["properties"], ExtraFields: map[string]any{}}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if name, ok := r.(string); ok {
				s.Required = append(s.Required, name)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(schema)) {
		if k != "properties" && k != "required" && k != "type" {
			s.ExtraFields[k] = schema[k]
		}
	}
	return s
}

// response turns the message into genai. Consecutive text blocks become one
// part: callers keep the last text part of a response.
//
// An answer of reasoning alone is returned with no parts: ADK would take it
// for unfinished and ask again with the model's content last — a prefill the
// API rejects. A budget spent before any answer is an error, as in
// openaicompat, so the fallback takes over with the reason in the log.
func (m *Model) response(msg *anthropic.Message, maxTokens int64) (*model.LLMResponse, error) {
	content := &genai.Content{Role: genai.RoleModel}
	substantive := false
	var last *genai.Part // the text part the next text block joins
	for _, b := range msg.Content {
		switch b := b.AsAny().(type) {
		case anthropic.ThinkingBlock:
			content.Parts = append(content.Parts, &genai.Part{Thought: true, Text: b.Thinking, ThoughtSignature: []byte(b.Signature)})
			last = nil
		case anthropic.RedactedThinkingBlock:
			content.Parts = append(content.Parts, &genai.Part{Thought: true, ThoughtSignature: []byte(redactedPrefix + b.Data)})
			last = nil
		case anthropic.TextBlock:
			if b.Text == "" {
				continue
			}
			if last != nil {
				last.Text += b.Text
				continue
			}
			last = genai.NewPartFromText(b.Text)
			content.Parts = append(content.Parts, last)
			substantive = true
		case anthropic.ToolUseBlock:
			args := map[string]any{}
			if raw := strings.TrimSpace(string(b.Input)); raw != "" && raw != "null" {
				if err := json.Unmarshal(b.Input, &args); err != nil {
					return nil, fmt.Errorf("claude %s: tool call %s: arguments are not JSON: %w", m.name, b.Name, err)
				}
			}
			content.Parts = append(content.Parts, &genai.Part{FunctionCall: &genai.FunctionCall{ID: b.ID, Name: b.Name, Args: args}})
			substantive = true
			last = nil
		}
	}
	if !substantive {
		if msg.StopReason == anthropic.StopReasonMaxTokens {
			return nil, fmt.Errorf("claude %s: the %d-token budget ran out before an answer (output_tokens=%d); raise MODEL_MAX_TOKENS or lower CLAUDE_EFFORT",
				m.name, maxTokens, msg.Usage.OutputTokens)
		}
		content.Parts = nil
	}
	prompt := msg.Usage.InputTokens + msg.Usage.CacheReadInputTokens + msg.Usage.CacheCreationInputTokens
	resp := &model.LLMResponse{
		Content:      content,
		FinishReason: finishReason(msg.StopReason),
		ModelVersion: string(msg.Model),
		TurnComplete: true,
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:        int32(prompt),
			CachedContentTokenCount: int32(msg.Usage.CacheReadInputTokens),
			CandidatesTokenCount:    int32(msg.Usage.OutputTokens),
			TotalTokenCount:         int32(prompt + msg.Usage.OutputTokens),
		},
	}
	if msg.StopReason == anthropic.StopReasonRefusal {
		resp.ErrorCode = "refusal"
		resp.ErrorMessage = strings.TrimSpace(string(msg.StopDetails.Category) + " " + msg.StopDetails.Explanation)
	}
	return resp, nil
}

func finishReason(r anthropic.StopReason) genai.FinishReason {
	switch r {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonToolUse, anthropic.StopReasonStopSequence:
		return genai.FinishReasonStop
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return genai.FinishReasonMaxTokens
	case anthropic.StopReasonRefusal:
		return genai.FinishReasonSafety
	case "":
		return genai.FinishReasonUnspecified
	default:
		return genai.FinishReasonOther
	}
}

// hasText reports a non-reasoning text part: a user content with one starts a
// turn.
func hasText(parts []*genai.Part) bool {
	for _, p := range parts {
		if p != nil && !p.Thought && p.Text != "" {
			return true
		}
	}
	return false
}
