package openaicompat

import (
	"context"
	"errors"
	"iter"
	"log/slog"

	"google.golang.org/adk/model"
	"google.golang.org/genai"
)

// Fallback runs a secondary model when the primary one cannot answer.
//
// Provider-side breakage is the common failure here, and it is rarely a clean
// outage: a model may be withdrawn from the catalogue (404), reject a request
// shape its sibling accepts, time out, or burn its whole budget on hidden
// reasoning and return nothing. All of those leave the pipeline with no text,
// so the wrapper treats "no usable answer" — not just a transport error — as
// the trigger and retries the whole request on the fallback model. A refusal
// (FinishReasonSafety, which the claude package reports for stop_reason
// "refusal") counts too: Claude Haiku has no server-side fallback, so a
// classifier false positive there is retried on the fallback model here.
//
// Context cancellation is never a fallback reason: that is our own shutdown.
type Fallback struct {
	primary  model.LLM
	fallback model.LLM
	logger   *slog.Logger
}

// NewFallback wires primary with a stand-in. A nil fallback (or one equal to
// the primary) yields the primary unchanged, so callers can pass config through
// without branching.
func NewFallback(primary, fallback model.LLM, logger *slog.Logger) model.LLM {
	if fallback == nil || primary == nil {
		return primary
	}
	if primary.Name() == fallback.Name() {
		return primary
	}
	return &Fallback{primary: primary, fallback: fallback, logger: logger}
}

func (f *Fallback) Name() string { return f.primary.Name() }

func (f *Fallback) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		responses, err := collect(ctx, f.primary, req, stream)

		switch {
		case ctx.Err() != nil:
			// Our own shutdown: pass the primary's outcome through untouched.
		case err != nil:
			f.logger.Warn("model unavailable, falling back",
				"primary", f.primary.Name(), "fallback", f.fallback.Name(), "err", err)
		case refused(responses):
			f.logger.Warn("model refused, falling back",
				"primary", f.primary.Name(), "fallback", f.fallback.Name())
		case !hasText(responses):
			f.logger.Warn("model returned no usable text, falling back",
				"primary", f.primary.Name(), "fallback", f.fallback.Name())
		default:
			emit(yield, responses, nil)
			return
		}

		if ctx.Err() != nil {
			emit(yield, responses, err)
			return
		}

		fbResponses, fbErr := collect(ctx, f.fallback, req, stream)
		if fbErr != nil {
			// Report both, so the log shows why each model failed.
			emit(yield, fbResponses, errors.Join(err, fbErr))
			return
		}
		f.logger.Info("fallback model answered", "model", f.fallback.Name())
		emit(yield, fbResponses, nil)
	}
}

func collect(ctx context.Context, m model.LLM, req *model.LLMRequest, stream bool) ([]*model.LLMResponse, error) {
	var out []*model.LLMResponse
	for resp, err := range m.GenerateContent(ctx, req, stream) {
		if err != nil {
			return out, err
		}
		out = append(out, resp)
	}
	return out, nil
}

// hasText reports whether the model produced anything usable — text or a tool
// call. An empty completion is a failure even when the API returned 200.
func hasText(responses []*model.LLMResponse) bool {
	for _, r := range responses {
		if r == nil || r.Content == nil {
			continue
		}
		for _, p := range r.Content.Parts {
			if p == nil {
				continue
			}
			if p.Text != "" || p.FunctionCall != nil {
				return true
			}
		}
	}
	return false
}

// refused reports a response the model's safety classifiers stopped.
func refused(responses []*model.LLMResponse) bool {
	for _, r := range responses {
		if r != nil && r.FinishReason == genai.FinishReasonSafety {
			return true
		}
	}
	return false
}

func emit(yield func(*model.LLMResponse, error) bool, responses []*model.LLMResponse, err error) {
	for _, r := range responses {
		if !yield(r, nil) {
			return
		}
	}
	if err != nil {
		yield(nil, err)
	}
}
