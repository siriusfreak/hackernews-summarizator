package nebius

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"hackernews-summarizator/internal/domain"
)

type Client struct {
	apiKey   string
	model    string
	baseURL  string
	language string
	http     *http.Client
}

func NewClient(apiKey, model, baseURL, language string) *Client {
	return &Client{
		apiKey:   apiKey,
		model:    model,
		baseURL:  baseURL,
		language: language,
		http:     &http.Client{Timeout: 180 * time.Second},
	}
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (c *Client) systemPrompt() string {
	return fmt.Sprintf(`You are a concise tech news summarizer for a Telegram channel.
Your task: summarize the article AND the community discussion (HackerNews comments).

Rules:
- Write in %s
- Keep the summary under 300 words
- Start with a 1-2 sentence TL;DR
- Then list key points from the article (use "- " for bullets)
- Then notable opinions/insights from the comments section
- IMPORTANT: Use ONLY plain text. NO markdown (no **, no ## , no ` + "`" + `). NO HTML tags. Use line breaks and "- " bullets for structure.
- Be objective and informative
- If article content seems missing or irrelevant, focus on what is available`, c.language)
}

func (c *Client) Summarize(ctx context.Context, story domain.Story, content domain.FetchedContent) (domain.Summary, error) {
	userPrompt := fmt.Sprintf("Title: %s\n\nArticle:\n%s\n\nHackerNews Comments:\n%s",
		story.Title, content.ArticleText, content.Comments)

	reqBody := chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: c.systemPrompt()},
			{Role: "user", Content: userPrompt},
		},
	}

	data, err := json.Marshal(reqBody)
	if err != nil {
		return domain.Summary{}, err
	}

	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return domain.Summary{}, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}

		summary, err := c.doSummarize(ctx, data, story)
		if err == nil {
			return summary, nil
		}
		lastErr = err
	}

	return domain.Summary{}, fmt.Errorf("nebius failed after retries: %w", lastErr)
}

func (c *Client) doSummarize(ctx context.Context, data []byte, story domain.Story) (domain.Summary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return domain.Summary{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return domain.Summary{}, fmt.Errorf("nebius request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return domain.Summary{}, fmt.Errorf("nebius returned %d: %s", resp.StatusCode, string(respBody))
	}

	var chatResp chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&chatResp); err != nil {
		return domain.Summary{}, fmt.Errorf("decode nebius response: %w", err)
	}

	if len(chatResp.Choices) == 0 {
		return domain.Summary{}, fmt.Errorf("no choices in nebius response")
	}

	return domain.Summary{
		StoryID:     story.ExternalID,
		SourceName:  story.SourceName,
		Title:       story.Title,
		ArticleURL:  story.URL,
		DiscussURL:  story.DiscussURL,
		Text:        chatResp.Choices[0].Message.Content,
		GeneratedAt: time.Now(),
	}, nil
}
