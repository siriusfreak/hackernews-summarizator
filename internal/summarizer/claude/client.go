// Package claude is the one-request summarizer over the Claude Messages API,
// the counterpart of package nebius: the article and its discussion in, a
// plain-text summary out, no tools and no judge.
package claude

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/summarizer"
)

// maxTokens is the answer's budget, reasoning included: a summary is under
// 300 words, the rest is room for adaptive thinking. It stays below the
// budget the SDK refuses to send without streaming.
const maxTokens = 16000

type Client struct {
	model    string
	language string
	effort   anthropic.OutputConfigEffort
	client   anthropic.Client
}

// NewClient builds the summarizer. effort is output_config.effort ("" for
// the model's default). The client reads nothing from the environment; the
// SDK retries 408, 409, 429, 5xx and connection errors twice with backoff.
// opts reach the SDK client (tests point it at a fake API).
func NewClient(apiKey, model, effort, language string, opts ...option.RequestOption) *Client {
	return &Client{
		model:    model,
		language: language,
		effort:   anthropic.OutputConfigEffort(effort),
		client: anthropic.NewClient(append([]option.RequestOption{
			option.WithoutEnvironmentDefaults(),
			option.WithAPIKey(apiKey),
		}, opts...)...),
	}
}

func (c *Client) Summarize(ctx context.Context, story domain.Story, content domain.FetchedContent) (domain.Summary, error) {
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(c.model),
		MaxTokens: maxTokens,
		System:    []anthropic.TextBlockParam{{Text: summarizer.DirectSystemPrompt(c.language)}},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(summarizer.DirectUserPrompt(story, content))),
		},
	}
	if c.effort != "" {
		params.OutputConfig.Effort = c.effort
	}
	msg, err := c.client.Messages.New(ctx, params)
	if err != nil {
		return domain.Summary{}, fmt.Errorf("claude request: %w", err)
	}
	if msg.StopReason == anthropic.StopReasonRefusal {
		return domain.Summary{}, fmt.Errorf("claude %s refused: %s %s", c.model, msg.StopDetails.Category, msg.StopDetails.Explanation)
	}

	var text strings.Builder
	for _, b := range msg.Content {
		if t, ok := b.AsAny().(anthropic.TextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return domain.Summary{}, fmt.Errorf("claude %s returned no text (stop_reason %q)", c.model, msg.StopReason)
	}

	return domain.Summary{
		StoryID:     story.ExternalID,
		SourceName:  story.SourceName,
		Title:       story.Title,
		ArticleURL:  story.URL,
		DiscussURL:  story.DiscussURL,
		Text:        text.String(),
		GeneratedAt: time.Now(),
	}, nil
}
