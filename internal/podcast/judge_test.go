package podcast

import (
	"context"
	"iter"
	"reflect"
	"sync"
	"testing"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"
)

func TestParseJudgeReply(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    []judgeFlag
		wantErr bool
	}{
		{name: "clean", raw: `{"unsupported":[]}`, want: []judgeFlag{}},
		{
			name: "flag",
			raw:  `{"unsupported":[{"line":12,"quote":"с двухтысячных","kind":"Number ","source_says":"с 2010-х"}]}`,
			want: []judgeFlag{{Line: 12, Quote: "с двухтысячных", Kind: "number", SourceSays: "с 2010-х"}},
		},
		{
			name: "wrapped in prose and a fence, string line number, null source",
			raw:  "Here is the result:\n```json\n{\"unsupported\":[{\"line\":\"7\",\"quote\":\"Гартнер\",\"kind\":\"entity\",\"source_says\":null}, \"junk\"]}\n```",
			want: []judgeFlag{{Line: 7, Quote: "Гартнер", Kind: "entity"}},
		},
		{name: "fractional line is invalid", raw: `{"unsupported":[{"line":1.5,"quote":"q","kind":"claim"}]}`, want: []judgeFlag{{Line: 0, Quote: "q", Kind: "claim"}}},
		{name: "not JSON", raw: "Everything checks out.", wantErr: true},
		{name: "truncated JSON", raw: `{"unsupported":[{"line":3,"quote":"x"`, wantErr: true},
		{name: "empty object is not clean", raw: `{}`, wantErr: true},
		{name: "null list is not clean", raw: `{"unsupported":null}`, wantErr: true},
		{name: "list of wrong type", raw: `{"unsupported":"none"}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseJudgeReply(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestStructuralReject(t *testing.T) {
	flat := []Turn{{0, "Первая строка про подписку."}, {1, "По данным Гартнера, сорок процентов перешли."}}
	cases := []struct {
		f    judgeFlag
		want string
	}{
		{judgeFlag{Line: 2, Quote: "По данным Гартнера", Kind: "attribution"}, ""},
		{judgeFlag{Line: 2, Quote: "сорок процентов перешли", Kind: "number"}, ""},
		{judgeFlag{Line: 0, Quote: "x", Kind: "number"}, "line out of range"},
		{judgeFlag{Line: 3, Quote: "x", Kind: "number"}, "line out of range"},
		{judgeFlag{Line: 2, Quote: "По данным Гартнера", Kind: "opinion"}, "unknown kind"},
		{judgeFlag{Line: 1, Quote: "По данным Гартнера", Kind: "attribution"}, "quote not in line"},
		{judgeFlag{Line: 1, Quote: "", Kind: "claim"}, "quote not in line"},
	}
	for _, tc := range cases {
		if got := structuralReject(tc.f, flat); got != tc.want {
			t.Errorf("structuralReject(%+v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}

// schemaLLM records the response schema of every request.
type schemaLLM struct {
	mu      sync.Mutex
	schemas []any
}

func (f *schemaLLM) Name() string { return "judge" }

func (f *schemaLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		f.mu.Lock()
		f.schemas = append(f.schemas, req.Config.ResponseJsonSchema)
		f.mu.Unlock()
		yield(&adkmodel.LLMResponse{Content: genai.NewContentFromText(`{"unsupported":[]}`, genai.RoleModel)}, nil)
	}
}

// Every judge call asks for its verdict as structured output: with a prompt
// alone Sonnet 5.5 sometimes wrote second thoughts after the JSON, and the
// segment went out unchecked.
func TestJudgeAsksForSchema(t *testing.T) {
	judge := &schemaLLM{}
	w := &Writer{judge: judge, logger: scriptTestLogger(), show: scriptTestShow}
	segs := []Segment{{Turns: []Turn{{Host: 0, Text: "Привет."}}}, {Turns: []Turn{{Host: 1, Text: "Пока."}}}}
	var st WriteStats
	w.judgeScript(context.Background(), "source", segs, "1 ноября", &st)
	if len(judge.schemas) != 2 || st.JudgeUnchecked != 0 {
		t.Fatalf("calls %d, unchecked %d", len(judge.schemas), st.JudgeUnchecked)
	}
	for _, s := range judge.schemas {
		if !reflect.DeepEqual(s, judgeSchema) {
			t.Fatalf("schema %v", s)
		}
	}
	// The schema must accept what the prompt asks for.
	if _, err := parseJudgeReply(`{"unsupported":[{"line":1,"quote":"Привет","kind":"claim","source_says":"nothing"}]}`); err != nil {
		t.Fatal(err)
	}
}
