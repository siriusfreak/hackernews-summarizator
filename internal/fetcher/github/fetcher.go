package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher"
)

// readMaxRunes is what read_repo_file hands the summarizer of one file, as
// its extract_url tool does of a page.
const readMaxRunes = 10000

// Fetcher is the content fetcher of the feed and the bot: a link into a
// GitHub repository is read as a repository (its Dossier), anything else —
// and a repository the API will not show (rate limit, outage, a private
// one) — goes to next, the page fetch.
type Fetcher struct {
	repos  *Client
	next   fetcher.ContentFetcher
	logger *slog.Logger
}

// NewFetcher wraps next. A nil repos sends everything to next.
func NewFetcher(repos *Client, next fetcher.ContentFetcher, logger *slog.Logger) *Fetcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Fetcher{repos: repos, next: next, logger: logger}
}

// Fetch implements fetcher.ContentFetcher. For a repository the article is
// the dossier, Title its headline and Repo its name; the discussion, when
// the story has one, still comes from next.
func (f *Fetcher) Fetch(ctx context.Context, story domain.Story) (domain.FetchedContent, error) {
	t, ok := ParseURL(story.URL)
	if !ok || f.repos == nil {
		return f.next.Fetch(ctx, story)
	}
	d, err := f.repos.Dossier(ctx, t)
	if err != nil {
		if ctx.Err() != nil {
			return domain.FetchedContent{}, ctx.Err()
		}
		f.logger.Warn("github: could not read the repository; fetching its page instead",
			"story", story.ExternalID, "repo", t.Repo(), "err", err)
		return f.next.Fetch(ctx, story)
	}
	f.logger.Info("github: repository read", "story", story.ExternalID, "repo", d.Repo, "runes", len([]rune(d.Text)))
	content := domain.FetchedContent{ArticleText: d.Text, Title: d.Title, Repo: d.Repo}
	if story.DiscussURL != "" {
		discussion := story
		discussion.URL = ""
		c, err := f.next.Fetch(ctx, discussion)
		if err != nil {
			f.logger.Warn("github: could not fetch the discussion; summarizing the repository alone",
				"story", story.ExternalID, "err", err)
		} else {
			content.Comments = c.Comments
		}
	}
	return content, nil
}

// ReadPath returns a file of a public repository as text, or the listing of
// a directory: the summarizer's read_repo_file tool. repo is "owner/name" or
// a link into the repository; path is relative to its root ("" lists the
// root). A file is read at the default branch through raw (no API quota); a
// path that is no file there is asked of the contents API, which lists a
// directory. A file over readMaxRunes is cut, and says so.
func (c *Client) ReadPath(ctx context.Context, repo, p string) (string, error) {
	owner, name, ok := splitRepo(repo)
	if !ok {
		return "", fmt.Errorf("repo %q: want \"owner/name\"", repo)
	}
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p != "" {
		text, cut, err := c.rawFile(ctx, owner, name, "", p)
		switch {
		case err == nil:
			out := truncateRunes(text, readMaxRunes)
			if cut || out != text {
				out += "\n(the file is longer; only its beginning is shown)"
			}
			return out, nil
		case !errors.Is(err, ErrNotFound):
			return "", err
		}
	}
	apiPath := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/contents"
	if p != "" {
		apiPath += "/" + escapePath(p)
	}
	body, _, err := c.get(ctx, apiPath, nil, "", maxJSONBytes)
	if err != nil {
		return "", err
	}
	var entries []struct {
		Name string `json:"name"`
		Type string `json:"type"` // "file" | "dir" | "symlink" | "submodule"
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		// An object, not a list: a file raw could not serve (a symlink, a
		// submodule). Nothing more to read.
		return "", fmt.Errorf("%s/%s: %q is not a readable file or directory", owner, name, p)
	}
	sort.Slice(entries, func(i, j int) bool {
		if (entries[i].Type == "dir") != (entries[j].Type == "dir") {
			return entries[i].Type == "dir"
		}
		return entries[i].Name < entries[j].Name
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Directory %s/%s:/%s\n", owner, name, p)
	for _, e := range entries {
		switch e.Type {
		case "dir":
			fmt.Fprintf(&b, "%s/\n", e.Name)
		default:
			fmt.Fprintf(&b, "%s (%d bytes)\n", e.Name, e.Size)
		}
	}
	return truncateRunes(strings.TrimSpace(b.String()), readMaxRunes), nil
}

// splitRepo reads "owner/name" or a link into a repository.
func splitRepo(repo string) (owner, name string, ok bool) {
	repo = strings.TrimSpace(repo)
	if t, ok := ParseURL(repo); ok {
		return t.Owner, t.Name, true
	}
	owner, name, found := strings.Cut(strings.Trim(repo, "/"), "/")
	name = strings.TrimSuffix(name, ".git")
	if !found || !validName(owner) || !validName(name) {
		return "", "", false
	}
	return owner, name, true
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}
