package github

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// TestLiveDossier prints the dossier of a real repository, to read what the
// summarizer will be given. Opt-in: it spends 8–12 requests of the API's
// hourly quota (60 without GITHUB_TOKEN).
//
//	GITHUB_LIVE=1 [GITHUB_LIVE_URL=https://github.com/owner/repo] [GITHUB_TOKEN=…] \
//	  go test -run TestLiveDossier -v ./internal/fetcher/github/
func TestLiveDossier(t *testing.T) {
	if os.Getenv("GITHUB_LIVE") != "1" {
		t.Skip("set GITHUB_LIVE=1 to read a real repository")
	}
	link := os.Getenv("GITHUB_LIVE_URL")
	if link == "" {
		link = "https://github.com/Niko1221/Strata"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := NewClient(os.Getenv("GITHUB_TOKEN"), slog.Default())
	d, ok, err := c.DossierFor(ctx, link)
	if err != nil || !ok {
		t.Fatalf("DossierFor(%s) = ok %v, err %v", link, ok, err)
	}
	t.Logf("repo %s, title %q, %d runes\n%s", d.Repo, d.Title, len([]rune(d.Text)), d.Text)
}
