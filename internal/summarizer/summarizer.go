package summarizer

import (
	"context"
	"fmt"

	"hackernews-summarizator/internal/domain"
)

type Summarizer interface {
	Summarize(ctx context.Context, story domain.Story, content domain.FetchedContent) (domain.Summary, error)
}

// DirectSystemPrompt is the system prompt of the one-request summarizers
// (packages nebius and claude): no tools, no judge.
func DirectSystemPrompt(language string) string {
	return fmt.Sprintf(`You are a concise tech news summarizer for a Telegram channel.
Your task: summarize the article AND the community discussion (HackerNews comments).

Rules:
- Write in %s
- Keep the summary under 300 words
- Start with a 1-2 sentence TL;DR
- Then list key points from the article (use "- " for bullets)
- Then notable opinions/insights from the comments section
- IMPORTANT: Use ONLY plain text. NO markdown (no **, no ## , no `+"`"+`). NO HTML tags. Use line breaks and "- " bullets for structure.
- Be objective and informative
- If article content seems missing or irrelevant, focus on what is available`, language)
}

// DirectUserPrompt hands the one-request summarizers the story.
func DirectUserPrompt(story domain.Story, content domain.FetchedContent) string {
	return fmt.Sprintf("Title: %s\n\nArticle:\n%s\n\nHackerNews Comments:\n%s",
		story.Title, content.ArticleText, content.Comments)
}
