package agent

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/github"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/model/openaicompat"
)

// TestLiveRepoSummary summarizes a real GitHub repository the way the bot
// does a link posted in the chat: the GitHub dossier, the production models
// with read_repo_file, Tavily for the web search. Opt-in: it costs real
// tokens and searches.
//
//	SUMMARY_LIVE=1 NEBIUS_API_KEY=… TAVILY_API_KEY=… [NEBIUS_BASE_URL=…] [GITHUB_TOKEN=…] \
//	  [SUMMARY_LIVE_URL=https://github.com/owner/repo] go test -run TestLiveRepoSummary -timeout 15m -v ./internal/summarizer/agent/
func TestLiveRepoSummary(t *testing.T) {
	if os.Getenv("SUMMARY_LIVE") != "1" {
		t.Skip("set SUMMARY_LIVE=1 (with NEBIUS_API_KEY and TAVILY_API_KEY) to summarize a real repository")
	}
	cfg, err := config.LoadForTools()
	if err != nil {
		t.Fatal(err)
	}
	link := os.Getenv("SUMMARY_LIVE_URL")
	if link == "" {
		link = "https://github.com/Niko1221/Strata"
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	opts := []openaicompat.Option{openaicompat.WithReasoningEffort(cfg.ReasoningEffort), openaicompat.WithMaxTokens(cfg.ModelMaxTokens)}
	llm := openaicompat.New(cfg.NebiusAPIKey, cfg.NebiusModel, cfg.NebiusBaseURL, opts...)
	judge := openaicompat.New(cfg.NebiusAPIKey, cfg.JudgeModel, cfg.NebiusBaseURL, opts...)
	tv := tavily.NewClient(cfg.TavilyAPIKey, logger)
	repos := github.NewClient(cfg.GitHubToken, logger)
	s, err := New(llm, judge, tv, repos, cfg.SummaryLanguage, cfg.MaxToolCalls, logger)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	story := domain.Story{SourceName: domain.SourceOnDemand, ExternalID: "live", URL: link, Title: "github.com"}
	content, err := github.NewFetcher(repos, tv, logger).Fetch(ctx, story)
	if err != nil {
		t.Fatal(err)
	}
	if content.Repo == "" {
		t.Fatalf("%s was not read as a repository", link)
	}
	story.Title = content.Title
	started := time.Now()
	sum, err := s.Summarize(ctx, story, content)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("took %s, %d words\ntitle: %s\ntags: %s\n\n%s", time.Since(started).Round(time.Second),
		len(strings.Fields(sum.Text)), sum.Title, strings.Join(sum.Tags, " "), sum.Text)
}
