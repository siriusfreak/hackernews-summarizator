package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/model"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
	"google.golang.org/genai"
)

// fakeAPI is a Messages API that answers with replies in turn and records the
// request bodies it got.
func fakeAPI(t *testing.T, replies ...func(w http.ResponseWriter)) (url string, sent func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "key" {
			t.Errorf("unexpected request %s key=%q", r.URL.Path, r.Header.Get("X-Api-Key"))
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		n := len(bodies)
		mu.Unlock()
		if n > len(replies) {
			t.Errorf("unexpected request #%d", n)
			w.WriteHeader(500)
			return
		}
		replies[n-1](w)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), bodies...)
	}
}

func testModel(url string, opts ...Option) *Model {
	opts = append([]Option{WithEffort("low"), WithRequestOptions(option.WithBaseURL(url), option.WithMaxRetries(0))}, opts...)
	return New("key", "claude-haiku-5-5", opts...)
}

func jsonReply(body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func sseReply(events ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			var head struct{ Type string }
			_ = json.Unmarshal([]byte(e), &head)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, e)
		}
	}
}

func signatureError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(400)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `+
		"`signature`"+` in `+"`thinking`"+` block."}}`)
}

const textAnswer = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-5-5",
	"content":[{"type":"text","text":"Готово."}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

// generate collects every response of one call.
func generate(t *testing.T, m model.LLM, req *model.LLMRequest) []*model.LLMResponse {
	t.Helper()
	var out []*model.LLMResponse
	for r, err := range m.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestToMessages(t *testing.T) {
	got := toMessages([]*genai.Content{
		genai.NewContentFromText("вопрос 1", genai.RoleUser),
		{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, ThoughtSignature: []byte("old")}, {Text: "ответ 1"}}},
		genai.NewContentFromText("вопрос 2", genai.RoleUser),
		{Role: genai.RoleModel, Parts: []*genai.Part{
			{Thought: true, ThoughtSignature: []byte("new")},
			{Thought: true, ThoughtSignature: []byte(redactedPrefix + "opaque")},
			{FunctionCall: &genai.FunctionCall{ID: "toolu_1", Name: "search_web", Args: map[string]any{"query": "q"}}},
			{FunctionCall: &genai.FunctionCall{Name: "extract_url"}},
		}},
		// ADK puts the results of parallel calls into separate contents.
		{Role: genai.RoleUser, Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{ID: "toolu_1", Name: "search_web", Response: map[string]any{"answer": "a"}}},
		}},
		{Role: genai.RoleUser, Parts: []*genai.Part{
			{FunctionResponse: &genai.FunctionResponse{Name: "extract_url", Response: map[string]any{"ok": true}}},
		}},
		// An answer of reasoning alone has no place in the history.
		{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, ThoughtSignature: []byte("lonely")}}},
	})
	raw, _ := json.Marshal(got)
	want := `[{"content":[{"text":"вопрос 1","type":"text"}],"role":"user"},` +
		`{"content":[{"text":"ответ 1","type":"text"}],"role":"assistant"},` + // the past turn's reasoning is gone
		`{"content":[{"text":"вопрос 2","type":"text"}],"role":"user"},` +
		`{"content":[{"signature":"new","thinking":"","type":"thinking"},{"data":"opaque","type":"redacted_thinking"},` +
		`{"id":"toolu_1","input":{"query":"q"},"name":"search_web","type":"tool_use"},` +
		`{"id":"toolu_adk_1","input":{},"name":"extract_url","type":"tool_use"}],"role":"assistant"},` +
		`{"content":[{"tool_use_id":"toolu_1","is_error":false,"content":[{"text":"{\"answer\":\"a\"}","type":"text"}],"type":"tool_result"},` +
		`{"tool_use_id":"toolu_adk_1","is_error":false,"content":[{"text":"{\"ok\":true}","type":"text"}],"type":"tool_result"}],"role":"user"}]`
	if string(raw) != want {
		t.Fatalf("messages\n got %s\nwant %s", raw, want)
	}
}

// Tool results lead the user message even when text comes first in the
// content.
func TestToMessagesToolResultsFirst(t *testing.T) {
	got := toMessages([]*genai.Content{
		genai.NewContentFromText("статья", genai.RoleUser),
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "toolu_1", Name: "search_web"}}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{
			{Text: "ещё"},
			{FunctionResponse: &genai.FunctionResponse{ID: "toolu_1", Name: "search_web", Response: map[string]any{}}},
		}},
	})
	if n := len(got); n != 3 || got[2].Content[0].OfToolResult == nil || got[2].Content[1].OfText == nil {
		t.Fatalf("messages %+v", got)
	}
}

func TestToMessagesNoPrefill(t *testing.T) {
	got := toMessages([]*genai.Content{
		genai.NewContentFromText("привет", genai.RoleUser),
		genai.NewContentFromText("привет!", genai.RoleModel),
	})
	if n := len(got); n != 3 || got[n-1].Role != anthropic.MessageParamRoleUser {
		t.Fatalf("the history must end with a user turn: %+v", got)
	}
}

// declarer is how ADK reads a function tool's declaration.
type declarer interface {
	Declaration() *genai.FunctionDeclaration
}

type searchArgs struct {
	Query string `json:"query" jsonschema:"what to search for"`
	Limit int    `json:"limit,omitempty"`
}

// A run cancelled at MAX_TOOL_CALLS leaves a call without a result, and the
// summarizer then asks for the summary in the same session.
func TestToMessagesOrphanCall(t *testing.T) {
	got := toMessages([]*genai.Content{
		genai.NewContentFromText("summarize", genai.RoleUser),
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "toolu_1", Name: "web_search"}}}},
		genai.NewContentFromText("Now write the summary. Do NOT use any tools.", genai.RoleUser),
	})
	if len(got) != 3 {
		t.Fatalf("messages %+v", got)
	}
	next := got[2].Content
	if len(next) != 2 || next[0].OfToolResult == nil || next[0].OfToolResult.ToolUseID != "toolu_1" || next[1].OfText == nil {
		raw, _ := json.Marshal(got[2])
		t.Fatalf("the orphan call needs a result before the user's text: %s", raw)
	}
}

func TestGenerate(t *testing.T) {
	url, sent := fakeAPI(t, jsonReply(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
		"content":[{"type":"thinking","thinking":"","signature":"sig"},{"type":"text","text":"Сначала "},{"type":"text","text":"поищу."},
		{"type":"tool_use","id":"toolu_1","name":"search_web","input":{"query":"rust"}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":0,"output_tokens":5}}`))
	m := testModel(url, WithMaxTokens(1234))

	// The schema exactly as an ADK function tool declares it.
	search, err := functiontool.New(functiontool.Config{Name: "search_web", Description: "Search the web."},
		func(tool.Context, searchArgs) (map[string]any, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	decl := search.(declarer).Declaration()

	resps := generate(t, m, &model.LLMRequest{
		Model:    "claude-sonnet-5-5", // ADK's name for the agent's model: the primary's, behind a fallback
		Contents: []*genai.Content{genai.NewContentFromText("статья", genai.RoleUser)},
		Config: &genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: "system 1"}, {Text: "system 2"}}},
			Temperature:       genai.Ptr[float32](0.3),
			TopP:              genai.Ptr[float32](0.9),
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
				decl,
				// A genai.Schema, upper-case types and all.
				{Name: "extract_url", Parameters: &genai.Schema{Type: genai.TypeObject,
					Properties: map[string]*genai.Schema{"url": {Type: genai.TypeString}}, Required: []string{"url"}}},
			}}},
		},
	})

	body := sent()[0]
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking", "tool_choice", "stream"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s must not be sent: %v", k, body[k])
		}
	}
	if body["model"] != "claude-haiku-5-5" || body["max_tokens"] != float64(1234) {
		t.Errorf("model/max_tokens: %v %v", body["model"], body["max_tokens"])
	}
	if eff := body["output_config"].(map[string]any)["effort"]; eff != "low" {
		t.Errorf("effort %v", eff)
	}
	if body["cache_control"] == nil {
		t.Error("the request must be cached up to its last block")
	}
	sys := body["system"].([]any)
	if len(sys) != 2 || sys[0].(map[string]any)["text"] != "system 1" || sys[1].(map[string]any)["text"] != "system 2" {
		t.Errorf("system %v", sys)
	}
	tools := body["tools"].([]any)
	first, last := tools[0].(map[string]any), tools[1].(map[string]any)
	if first["description"] != "Search the web." {
		t.Errorf("description %v", first["description"])
	}
	schema := first["input_schema"].(map[string]any)
	query := schema["properties"].(map[string]any)["query"].(map[string]any)
	if schema["type"] != "object" || query["type"] != "string" || query["description"] != "what to search for" ||
		fmt.Sprint(schema["required"]) != "[query]" || schema["additionalProperties"] != false {
		t.Errorf("schema lost fields: %v", schema)
	}
	if s := last["input_schema"].(map[string]any); fmt.Sprint(s["properties"]) != "map[url:map[type:string]]" || fmt.Sprint(s["required"]) != "[url]" {
		t.Errorf("genai.Schema not lowered: %v", s)
	}
	if first["cache_control"] != nil || last["cache_control"] == nil {
		t.Error("the cache breakpoint goes on the last tool only")
	}

	if len(resps) != 1 {
		t.Fatalf("one response expected, got %d", len(resps))
	}
	r := resps[0]
	parts := r.Content.Parts
	if len(parts) != 3 || !parts[0].Thought || string(parts[0].ThoughtSignature) != "sig" ||
		parts[1].Text != "Сначала поищу." || parts[2].FunctionCall.ID != "toolu_1" || parts[2].FunctionCall.Args["query"] != "rust" {
		t.Fatalf("parts %+v", parts)
	}
	u := r.UsageMetadata
	if r.FinishReason != genai.FinishReasonStop || !r.TurnComplete || u.PromptTokenCount != 100 || u.CachedContentTokenCount != 90 ||
		u.CandidatesTokenCount != 5 || u.TotalTokenCount != 105 {
		t.Fatalf("response %+v usage %+v", r, u)
	}
}

// Only a budget the SDK will not send plainly goes over a stream; the
// streamed message is accumulated into the same one response.
// A caller's response schema goes out as structured output, next to effort.
func TestStructuredOutput(t *testing.T) {
	reply := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"{\"unsupported\":[]}"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	url, sent := fakeAPI(t, jsonReply(reply), jsonReply(reply), jsonReply(reply))
	m := testModel(url)
	schema := map[string]any{"type": "object", "properties": map[string]any{"unsupported": map[string]any{"type": "array"}},
		"required": []any{"unsupported"}, "additionalProperties": false}

	resps := generate(t, m, &model.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText("judge", genai.RoleUser)},
		Config:   &genai.GenerateContentConfig{ResponseMIMEType: "application/json", ResponseJsonSchema: schema},
	})
	if got := resps[len(resps)-1].Content.Parts[0].Text; got != `{"unsupported":[]}` {
		t.Fatalf("text %q", got)
	}
	oc := sent()[0]["output_config"].(map[string]any)
	format, _ := oc["format"].(map[string]any)
	if oc["effort"] != "low" || format["type"] != "json_schema" {
		t.Fatalf("output_config %v", oc)
	}
	if got, _ := json.Marshal(format["schema"]); string(got) != `{"additionalProperties":false,"properties":{"unsupported":{"type":"array"}},"required":["unsupported"],"type":"object"}` {
		t.Fatalf("schema %s", got)
	}

	// A genai.Schema has upper-case type names; the API wants JSON Schema.
	generate(t, m, &model.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText("judge", genai.RoleUser)},
		Config: &genai.GenerateContentConfig{ResponseSchema: &genai.Schema{Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{"ok": {Type: genai.TypeBoolean}}}},
	})
	format = sent()[1]["output_config"].(map[string]any)["format"].(map[string]any)
	if got, _ := json.Marshal(format["schema"]); !strings.Contains(string(got), `"type":"object"`) || !strings.Contains(string(got), `"type":"boolean"`) {
		t.Fatalf("types were not lowered: %s", got)
	}

	// Without a schema the answer stays free text.
	generate(t, m, &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("write", genai.RoleUser)}})
	if _, ok := sent()[2]["output_config"].(map[string]any)["format"]; ok {
		t.Fatal("no schema, no format")
	}
}

func TestStreamingForLargeBudget(t *testing.T) {
	url, sent := fakeAPI(t,
		jsonReply(textAnswer),
		sseReply(
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Длинная "}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"статья."}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":12}}`,
			`{"type":"message_stop"}`,
		),
	)
	req := &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("пиши", genai.RoleUser)}}

	generate(t, testModel(url, WithMaxTokens(DefaultMaxTokens)), req)
	resps := generate(t, testModel(url, WithMaxTokens(64000)), req)

	bodies := sent()
	if _, ok := bodies[0]["stream"]; ok {
		t.Errorf("a %d-token budget is sent plainly", DefaultMaxTokens)
	}
	if bodies[1]["stream"] != true || bodies[1]["max_tokens"] != float64(64000) {
		t.Errorf("a 64000-token budget must stream: stream=%v max_tokens=%v", bodies[1]["stream"], bodies[1]["max_tokens"])
	}
	if len(resps) != 1 {
		t.Fatalf("one response expected, got %d", len(resps))
	}
	r := resps[0]
	if len(r.Content.Parts) != 2 || string(r.Content.Parts[0].ThoughtSignature) != "sig" || r.Content.Parts[1].Text != "Длинная статья." ||
		r.Partial || r.FinishReason != genai.FinishReasonStop || r.UsageMetadata.CandidatesTokenCount != 12 {
		t.Fatalf("response %+v parts %+v", r, r.Content.Parts)
	}
}

// A reasoning signature the API no longer accepts (the history before it
// changed): the request is repeated once without any reasoning, on both the
// plain and the streamed path.
func TestRetriesWithoutThinking(t *testing.T) {
	streamed := sseReply(
		`{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Готово."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	)
	for _, tc := range []struct {
		name      string
		maxTokens int
		answer    func(w http.ResponseWriter)
	}{{"plain", 1000, jsonReply(textAnswer)}, {"streamed", 64000, streamed}} {
		t.Run(tc.name, func(t *testing.T) {
			url, sent := fakeAPI(t, signatureError, tc.answer)
			resps := generate(t, testModel(url, WithMaxTokens(tc.maxTokens)), &model.LLMRequest{Contents: []*genai.Content{
				genai.NewContentFromText("статья", genai.RoleUser),
				{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, ThoughtSignature: []byte("sig")},
					{FunctionCall: &genai.FunctionCall{ID: "toolu_1", Name: "search_web"}}}},
				{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "toolu_1", Name: "search_web", Response: map[string]any{}}}}},
			}})
			if len(resps) != 1 || resps[0].Content.Parts[0].Text != "Готово." {
				t.Fatalf("responses %+v", resps)
			}
			bodies := sent()
			if len(bodies) != 2 {
				t.Fatalf("one retry expected, got %d requests", len(bodies))
			}
			first, _ := json.Marshal(bodies[0]["messages"])
			retry, _ := json.Marshal(bodies[1]["messages"])
			if !strings.Contains(string(first), `"signature":"sig"`) {
				t.Fatalf("the current turn's reasoning goes back first: %s", first)
			}
			if strings.Contains(string(retry), "thinking") || !strings.Contains(string(retry), "tool_use") {
				t.Fatalf("the retry keeps tool calls and drops reasoning: %s", retry)
			}
		})
	}
}

// Any other 400 is not retried.
func TestOtherErrorsAreNotRetried(t *testing.T) {
	url, sent := fakeAPI(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`)
	})
	var gotErr error
	for _, err := range testModel(url).GenerateContent(context.Background(), &model.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText("статья", genai.RoleUser)}}, false) {
		gotErr = err
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "prompt is too long") || !strings.Contains(gotErr.Error(), "claude-haiku-5-5") {
		t.Fatalf("error %v", gotErr)
	}
	if n := len(sent()); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

func message(t *testing.T, body string) *anthropic.Message {
	t.Helper()
	var msg anthropic.Message
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatal(err)
	}
	return &msg
}

func TestResponseThoughtOnly(t *testing.T) {
	r, err := New("key", "claude-haiku-5-5").response(message(t, `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5",
		"content":[{"type":"thinking","thinking":"","signature":"s"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if r.Content == nil || len(r.Content.Parts) != 0 {
		t.Fatalf("an answer of reasoning alone would make ADK ask again with a prefill: %+v", r.Content)
	}
}

func TestResponseRefusal(t *testing.T) {
	r, err := New("key", "claude-haiku-5-5").response(message(t, `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],
		"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"nope"},"usage":{"input_tokens":1,"output_tokens":0}}`), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if r.FinishReason != genai.FinishReasonSafety || r.ErrorCode != "refusal" || r.ErrorMessage != "cyber nope" {
		t.Fatalf("refusal %+v", r)
	}
}

// A budget spent on reasoning before any answer is an error, so the fallback
// takes over with the reason in the log.
func TestResponseBudgetSpentOnReasoning(t *testing.T) {
	_, err := New("key", "claude-haiku-5-5").response(message(t, `{"id":"m","type":"message","role":"assistant","model":"claude-haiku-5-5",
		"content":[{"type":"thinking","thinking":"","signature":"s"}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":1000}}`), 1000)
	if err == nil || !strings.Contains(err.Error(), "1000-token budget") {
		t.Fatalf("error %v", err)
	}
}

// The agent loop as the summarizer runs it: ADK calls the tool Claude asked
// for, sends its result back under the call's id with the turn's reasoning,
// and ends on Claude's text.
func TestAgentLoop(t *testing.T) {
	url, sent := fakeAPI(t,
		jsonReply(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
			"content":[{"type":"thinking","thinking":"","signature":"sig1"},{"type":"tool_use","id":"toolu_1","name":"search_web","input":{"query":"rust"}}],
			"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`),
		jsonReply(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-5-5",
			"content":[{"type":"thinking","thinking":"","signature":"sig2"},{"type":"text","text":"TL;DR: всё хорошо."}],
			"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":5}}`),
	)
	var searched string
	search, err := functiontool.New(functiontool.Config{Name: "search_web", Description: "Search the web."},
		func(_ tool.Context, in searchArgs) (map[string]any, error) {
			searched = in.Query
			return map[string]any{"results": []string{"Rust 2.0"}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	a, err := llmagent.New(llmagent.Config{Name: "news_summarizer", Model: testModel(url), Instruction: "Summarize.", Tools: []tool.Tool{search}})
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.InMemoryService()
	r, err := runner.New(runner.Config{AppName: "test", Agent: a, SessionService: sessions})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sess, err := sessions.Create(ctx, &session.CreateRequest{AppName: "test", UserID: "system"})
	if err != nil {
		t.Fatal(err)
	}
	var final string
	for ev, err := range r.Run(ctx, "system", sess.Session.ID(), genai.NewContentFromText("статья", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p.Text != "" {
					final = p.Text
				}
			}
		}
	}
	if searched != "rust" || final != "TL;DR: всё хорошо." {
		t.Fatalf("searched %q, final %q", searched, final)
	}
	bodies := sent()
	if len(bodies) != 2 {
		t.Fatalf("%d requests, want 2", len(bodies))
	}
	msgs, _ := json.Marshal(bodies[1]["messages"])
	for _, want := range []string{`"signature":"sig1"`, `"id":"toolu_1"`, `"tool_use_id":"toolu_1"`, `Rust 2.0`} {
		if !strings.Contains(string(msgs), want) {
			t.Errorf("second request lacks %s: %s", want, msgs)
		}
	}
	var history []map[string]any
	_ = json.Unmarshal(msgs, &history)
	if n := len(history); n != 3 || history[n-1]["role"] != "user" {
		t.Errorf("history %s", msgs)
	}
}
