package podcast

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// judgeFlag is one line the judge could not find support for.
type judgeFlag struct {
	Line       int // global 1-based line number
	Quote      string
	Kind       string
	SourceSays string
}

// judgeKinds are the only kinds the judge prompt defines; anything else is a
// malformed flag.
var judgeKinds = map[string]bool{
	"number": true, "entity": true, "event": true, "attribution": true, "experience": true, "claim": true,
}

// judgeSchema is the verdict the prompt asks for, as structured output. The
// kind stays a free string: an unknown kind is dropped by structuralReject
// and logged, which says more than a schema refusal would.
var judgeSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"unsupported": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"line":        map[string]any{"type": "integer"},
					"quote":       map[string]any{"type": "string"},
					"kind":        map[string]any{"type": "string"},
					"source_says": map[string]any{"type": "string"},
				},
				"required":             []any{"line", "quote", "kind", "source_says"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []any{"unsupported"},
	"additionalProperties": false,
}

// judgeScript fact-checks every segment against the WHOLE article, one call
// per segment, all in parallel (the judge takes 10–45 s per call). The whole
// article is the source so a callback to another section is not flagged.
//
// Only a structural filter is applied to the flags: a content filter (the
// digest's digit/attribution regex, or a Russian number-word equivalent) was
// prototyped and removed 10 flags in planted tests — every one a real error,
// zero false positives removed. A verdict that fails to parse twice is "not
// checked" and logged as such, never read as clean: one unretried failure in
// testing silently returned zero flags.
func (w *Writer) judgeScript(ctx context.Context, source string, segs []Segment, episodeDate string, st *WriteStats) []judgeFlag {
	if w.judge == nil {
		w.logger.Warn("podcast: no judge model, script is NOT fact-checked")
		st.JudgeUnchecked = len(segs)
		return nil
	}
	names := [2]string{w.show.Hosts[0].Name, w.show.Hosts[1].Name}
	flat, starts := flattenTurns(segs)

	results := make([][]judgeFlag, len(segs))
	checked := make([]bool, len(segs))
	took := make([]time.Duration, len(segs))
	var g errgroup.Group
	for i := range segs {
		if len(segs[i].Turns) == 0 {
			checked[i] = true
			continue
		}
		g.Go(func() error {
			began := time.Now()
			defer func() { took[i] = time.Since(began) }()
			prompt, err := fillPrompt(scriptPrompts.judge, map[string]string{
				"HOST_A": names[0], "HOST_B": names[1], "EPISODE_DATE": episodeDate,
				"SOURCE": source, "NUMBERED_SCRIPT": numberedTurns(segs[i].Turns, names, starts[i]),
			})
			if err != nil {
				w.logger.Error("podcast: judge prompt", "err", err)
				return nil
			}
			for attempt := 1; attempt <= 2; attempt++ {
				raw, _, err := completeJSON(ctx, w.judge, prompt, judgeSchema)
				if err == nil {
					flags, perr := parseJudgeReply(raw)
					if perr == nil {
						results[i], checked[i] = flags, true
						return nil
					}
					err = fmt.Errorf("%w: %s", perr, clipForLog(raw, 200))
				}
				if ctx.Err() != nil {
					return nil
				}
				w.logger.Warn("podcast: judge verdict unusable", "segment", i, "attempt", attempt, "err", err)
			}
			return nil
		})
	}
	_ = g.Wait() // the goroutines never fail; an unusable verdict is "not checked"

	var kept []judgeFlag
	for i := range segs {
		if checked[i] {
			w.logger.Info("podcast: judge verdict", "segment", i, "flags", len(results[i]),
				"latency", took[i].Round(100*time.Millisecond).String())
		}
		if !checked[i] {
			st.JudgeUnchecked++
			w.logger.Warn("podcast: segment NOT fact-checked (judge failed twice)", "segment", i,
				"lines", fmt.Sprintf("%d-%d", starts[i], starts[i]+len(segs[i].Turns)-1))
			continue
		}
		for _, f := range results[i] {
			if reason := structuralReject(f, flat); reason != "" {
				st.JudgeDropped++
				w.logger.Info("podcast: judge flag dropped", "line", f.Line, "kind", f.Kind, "quote", f.Quote, "reason", reason)
				continue
			}
			kept = append(kept, f)
			w.logger.Info("podcast: judge flag", "line", f.Line, "kind", f.Kind, "quote", f.Quote, "source_says", f.SourceSays)
		}
	}
	st.JudgeFlags = len(kept)
	return kept
}

// structuralReject says why a flag is malformed, or "" to keep it: the line
// must exist, the kind must be known, and the quote must be in that line.
func structuralReject(f judgeFlag, flat []Turn) string {
	switch {
	case f.Line < 1 || f.Line > len(flat):
		return "line out of range"
	case !judgeKinds[f.Kind]:
		return "unknown kind"
	case !quoteInText(f.Quote, flat[f.Line-1].Text):
		return "quote not in line"
	}
	return ""
}

// parseJudgeReply reads {"unsupported":[…]}. The list must be present: `{}`
// or `{"unsupported": null}` is a malformed verdict, not a clean one.
func parseJudgeReply(raw string) ([]judgeFlag, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		obj, ok := judgeJSONObject(raw)
		if !ok {
			return nil, fmt.Errorf("no JSON object in judge reply")
		}
		if err := json.Unmarshal([]byte(obj), &top); err != nil {
			return nil, fmt.Errorf("parse judge reply: %w", err)
		}
	}
	list, ok := top["unsupported"]
	if !ok || bytes.Equal(bytes.TrimSpace(list), []byte("null")) {
		return nil, fmt.Errorf("judge reply has no \"unsupported\" list")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(list, &items); err != nil {
		return nil, fmt.Errorf("judge \"unsupported\" is not a list: %w", err)
	}
	flags := make([]judgeFlag, 0, len(items))
	for _, it := range items {
		var m map[string]any
		if json.Unmarshal(it, &m) != nil {
			continue // a bare string or number is not a flag
		}
		flags = append(flags, judgeFlag{
			Line:       judgeInt(m["line"]),
			Quote:      judgeString(m["quote"]),
			Kind:       strings.ToLower(strings.TrimSpace(judgeString(m["kind"]))),
			SourceSays: strings.TrimSpace(judgeString(m["source_says"])),
		})
	}
	return flags, nil
}

func judgeInt(v any) int {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) {
			return int(x)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return 0
}

func judgeString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// judgeJSONObject cuts from the first "{" to the last "}" — models wrap JSON
// in prose or code fences.
func judgeJSONObject(text string) (string, bool) {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start == -1 || end <= start {
		return "", false
	}
	return text[start : end+1], true
}

// flattenTurns lists all turns in order and the global 1-based number of each
// segment's first turn.
func flattenTurns(segs []Segment) ([]Turn, []int) {
	var flat []Turn
	starts := make([]int, len(segs))
	for i, s := range segs {
		starts[i] = len(flat) + 1
		flat = append(flat, s.Turns...)
	}
	return flat, starts
}
