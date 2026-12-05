package tavily

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"hackernews-summarizator/internal/domain"
)

const (
	extractURL = "https://api.tavily.com/extract"
	searchURL  = "https://api.tavily.com/search"
)

type Client struct {
	apiKey  string
	http    *http.Client
	limiter *rate.Limiter
	logger  *slog.Logger
}

func NewClient(apiKey string, logger *slog.Logger) *Client {
	return &Client{
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 60 * time.Second},
		limiter: rate.NewLimiter(rate.Every(time.Second), 1),
		logger:  logger,
	}
}

// --- Extract API ---

type extractRequest struct {
	URLs         []string `json:"urls"`
	ExtractDepth string   `json:"extract_depth"`
	Format       string   `json:"format"`
	APIKey       string   `json:"api_key"`
}

type extractResponse struct {
	Results       []ExtractResult `json:"results"`
	FailedResults []struct {
		URL   string `json:"url"`
		Error string `json:"error"`
	} `json:"failed_results"`
}

type ExtractResult struct {
	URL        string `json:"url"`
	RawContent string `json:"raw_content"`
}

// --- Search API ---

type searchRequest struct {
	Query       string `json:"query"`
	SearchDepth string `json:"search_depth"`
	MaxResults  int    `json:"max_results"`
	APIKey      string `json:"api_key"`
}

type searchResponse struct {
	Results []SearchResult `json:"results"`
}

type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

// Fetch implements fetcher.ContentFetcher — extracts article + discussion.
func (c *Client) Fetch(ctx context.Context, story domain.Story) (domain.FetchedContent, error) {
	var content domain.FetchedContent

	var urls []string
	if story.URL != "" {
		urls = append(urls, story.URL)
	}
	if story.DiscussURL != "" {
		urls = append(urls, story.DiscussURL)
	}
	if len(urls) == 0 {
		return content, fmt.Errorf("no URLs to fetch for story %s", story.ExternalID)
	}

	results, err := c.Extract(ctx, urls)
	if err != nil {
		return content, fmt.Errorf("extract failed for story %s: %w", story.ExternalID, err)
	}

	for _, r := range results {
		text := truncate(r.RawContent, 15000)
		if strings.EqualFold(r.URL, story.URL) || r.URL == story.URL {
			content.ArticleText = text
			content.Title = firstHeading(r.RawContent)
		} else {
			content.Comments = text
		}
	}

	if content.ArticleText == "" && content.Comments == "" {
		return content, fmt.Errorf("no content extracted for story %s", story.ExternalID)
	}

	return content, nil
}

// Extract fetches content from specific URLs via Tavily Extract API.
func (c *Client) Extract(ctx context.Context, urls []string) ([]ExtractResult, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	body := extractRequest{
		URLs:         urls,
		ExtractDepth: "advanced",
		Format:       "markdown",
		APIKey:       c.apiKey,
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}

		results, err := c.doExtract(ctx, data)
		if err == nil {
			return results, nil
		}
		lastErr = err
		c.logger.Warn("tavily extract failed, retrying", "attempt", attempt+1, "err", err)
	}

	return nil, fmt.Errorf("tavily extract failed after retries: %w", lastErr)
}

// Search performs a web search via Tavily Search API.
func (c *Client) Search(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	body := searchRequest{
		Query:       query,
		SearchDepth: "advanced",
		MaxResults:  maxResults,
		APIKey:      c.apiKey,
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, searchURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tavily search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("tavily search returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result searchResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return result.Results, nil
}

func (c *Client) doExtract(ctx context.Context, data []byte) ([]ExtractResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, extractURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("tavily returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result extractResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	for _, f := range result.FailedResults {
		c.logger.Warn("tavily failed to extract URL", "url", f.URL, "error", f.Error)
	}

	return result.Results, nil
}

// headingLinkRe is a markdown link inside a heading; the heading keeps its text.
var headingLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// firstHeading is the page's H1 as Tavily's markdown renders it ("# Title"),
// looked for among the first lines only: further down, a "# " line is more
// likely a comment's heading or a code block's comment than the page's own.
// "" when there is none.
func firstHeading(md string) string {
	lines := strings.SplitN(md, "\n", 80)
	for _, l := range lines[:min(len(lines), 79)] {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), "# ")
		if !ok {
			continue
		}
		rest = strings.ReplaceAll(headingLinkRe.ReplaceAllString(rest, "$1"), "**", "")
		rest = strings.Trim(strings.Join(strings.Fields(rest), " "), "*_ ")
		if rest == "" {
			continue
		}
		if r := []rune(rest); len(r) > 200 {
			rest = string(r[:200]) + "…"
		}
		return rest
	}
	return ""
}

func truncate(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}
