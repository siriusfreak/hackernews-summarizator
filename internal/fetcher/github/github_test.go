package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
)

func TestParseURL(t *testing.T) {
	cases := []struct {
		raw  string
		want Target
		ok   bool
	}{
		{"https://github.com/Niko1221/Strata", Target{Owner: "Niko1221", Name: "Strata"}, true},
		{"https://www.github.com/Niko1221/Strata/", Target{Owner: "Niko1221", Name: "Strata"}, true},
		{"http://github.com/golang/go.git", Target{Owner: "golang", Name: "go"}, true},
		{"https://github.com/Niko1221/Strata#readme", Target{Owner: "Niko1221", Name: "Strata"}, true},
		{"https://github.com/Niko1221/Strata?tab=readme-ov-file", Target{Owner: "Niko1221", Name: "Strata"}, true},
		{"https://github.com/Niko1221/Strata/blob/main/docs/HOW_IT_WORKS.md",
			Target{Owner: "Niko1221", Name: "Strata", Ref: "main", Path: "docs/HOW_IT_WORKS.md", Blob: true}, true},
		{"https://github.com/Niko1221/Strata/tree/main/bench/results",
			Target{Owner: "Niko1221", Name: "Strata", Ref: "main", Path: "bench/results"}, true},
		{"https://github.com/Niko1221/Strata/tree/dev", Target{Owner: "Niko1221", Name: "Strata", Ref: "dev"}, true},
		{"https://github.com/Niko1221/Strata/releases/tag/v0.1.35",
			Target{Owner: "Niko1221", Name: "Strata", Tag: "v0.1.35"}, true},
		{"https://github.com/Niko1221/Strata/releases", Target{Owner: "Niko1221", Name: "Strata"}, true},
		// An article of its own, or not a repository at all.
		{"https://github.com/Niko1221/Strata/issues/486", Target{}, false},
		{"https://github.com/Niko1221/Strata/pull/12", Target{}, false},
		{"https://github.com/Niko1221/Strata/discussions/3", Target{}, false},
		{"https://github.com/Niko1221/Strata/commit/abc123", Target{}, false},
		{"https://github.com/Niko1221", Target{}, false},
		{"https://github.com/topics/llm", Target{}, false},
		{"https://github.com/orgs/QwenLM/repositories", Target{}, false},
		{"https://gist.github.com/someone/0123abcd", Target{}, false},
		{"https://gitlab.com/owner/repo", Target{}, false},
		{"ftp://github.com/owner/repo", Target{}, false},
		{"https://github.com/owner/re po", Target{}, false},
	}
	for _, c := range cases {
		got, ok := ParseURL(c.raw)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseURL(%q) = %+v, %v; want %+v, %v", c.raw, got, ok, c.want, c.ok)
		}
	}
}

// fakeGitHub serves the API and raw endpoints one repository needs, and
// records every request path.
type fakeGitHub struct {
	t        *testing.T
	api, raw *httptest.Server
	mu       sync.Mutex
	paths    []string
	// rateLimited refuses the repository's own record as GitHub does when
	// the quota is spent.
	rateLimited bool
	// broken are API paths that answer 500.
	broken map[string]bool
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{t: t, broken: map[string]bool{}}
	f.api = httptest.NewServer(http.HandlerFunc(f.serveAPI))
	f.raw = httptest.NewServer(http.HandlerFunc(f.serveRaw))
	t.Cleanup(func() { f.api.Close(); f.raw.Close() })
	return f
}

func (f *fakeGitHub) client(token string) *Client {
	c := NewClient(token, slog.New(slog.NewTextHandler(io.Discard, nil)), WithBaseURLs(f.api.URL, f.raw.URL))
	c.now = func() time.Time { return time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC) }
	return c
}

func (f *fakeGitHub) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if r.URL.RawQuery != "" {
		p += "?" + r.URL.RawQuery
	}
	f.paths = append(f.paths, p)
}

func (f *fakeGitHub) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.paths)
}

const strataREADME = `<h1 align="center">Strata</h1>

<p align="center"><b>Run a 125-billion-parameter AI model on your own gaming PC</b><br>
NVIDIA or AMD graphics card (12 GB or more) · Windows or Linux</p>

[![CI](https://img.shields.io/badge/ci-green.svg)](https://github.com/x/actions)
<!-- a maintainer's note -->

Strata runs **[Qwen3.8-Flash-Next](https://huggingface.co/Qwen/Qwen3.8-Flash-Next)** on a normal PC &amp; nothing leaves it.
![screenshot](docs/media/shot.webp)

` + "```bash\n" + `line 1
line 2
line 3
line 4
line 5
line 6
line 7
line 8
line 9
line 10
line 11
line 12
line 13
line 14
` + "```\n" + `
Uses std::vector<int> internally.`

func (f *fakeGitHub) serveAPI(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	if r.Header.Get("User-Agent") == "" {
		f.t.Errorf("%s: no User-Agent (the API refuses requests without one)", r.URL.Path)
	}
	if f.broken[r.URL.Path] {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	const base = "/repos/Niko1221/Strata"
	switch r.URL.Path {
	case base:
		if f.rateLimited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1790000000")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
			return
		}
		fmt.Fprint(w, `{"full_name":"Niko1221/Strata","description":"Qwen3.8-Flash-Next on any consumer hardware: one-click install. Strata inference engine.",
			"homepage":"","stargazers_count":5576,"forks_count":499,"subscribers_count":42,"open_issues_count":107,
			"language":"C++","license":{"spdx_id":"MIT","name":"MIT License"},"topics":["llm","moe"],
			"created_at":"2026-09-24T16:40:20Z","pushed_at":"2026-10-02T09:05:27Z","default_branch":"main",
			"archived":false,"fork":false}`)
	case base + "/languages":
		fmt.Fprint(w, `{"C++":5500,"Python":2300,"Cuda":1800,"CMake":100,"Shell":20}`)
	case base + "/contributors":
		w.Header().Set("Link", `<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=3>; rel="last"`)
		fmt.Fprint(w, `[{"login":"Niko1221","contributions":366,"type":"User"},{"login":"helper","contributions":21,"type":"User"}]`)
	case base + "/releases":
		fmt.Fprint(w, `[{"tag_name":"v0.1.35","published_at":"2026-10-02T09:05:28Z","body":"AMD on Windows no longer crashes (#468).\n\n![img](x.png)"},
			{"tag_name":"v0.2.0-rc","draft":true,"body":"secret"},
			{"tag_name":"v0.1.0","published_at":"2026-09-24T18:00:00Z","body":"First."}]`)
	case base + "/git/trees/main":
		if r.URL.Query().Get("recursive") != "1" {
			f.t.Errorf("tree asked without recursive=1: %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"truncated":false,"tree":[
			{"path":"README.md","type":"blob","size":11000},
			{"path":"LICENSE","type":"blob","size":1000},
			{"path":"CONTRIBUTING.md","type":"blob","size":500},
			{"path":"AGENTS.md","type":"blob","size":4000},
			{"path":"docs","type":"tree"},
			{"path":"docs/HOW_IT_WORKS.md","type":"blob","size":9000},
			{"path":"docs/INSTALL.md","type":"blob","size":9000},
			{"path":"bench/results/2026-09-24-final/README.md","type":"blob","size":900},
			{"path":"bench/results/2026-09-29-split/README.md","type":"blob","size":900},
			{"path":"third_party/llama.cpp/docs/build.md","type":"blob","size":900},
			{"path":"src/core/engine.cpp","type":"blob","size":90000}]}`)
	case base + "/readme":
		if got := r.Header.Get("Accept"); got != "application/vnd.github.raw" {
			f.t.Errorf("README asked with Accept %q", got)
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, strataREADME)
	case base + "/commits":
		fmt.Fprint(w, `[{"commit":{"message":"Engine 0.1.35: Windows AMD fix\n\nlong body","author":{"name":"N","date":"2026-10-02T09:00:00Z"}},"author":{"login":"Niko1221"}},
			{"commit":{"message":"docs: typo","author":{"name":"Someone Else","date":"2026-10-01T09:00:00Z"}},"author":null}]`)
	case base + "/issues":
		if q := r.URL.Query(); q.Get("sort") != "comments" || q.Get("state") != "open" {
			f.t.Errorf("issues asked with %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `[{"number":12,"title":"Add ARM","comments":9,"created_at":"2026-09-25T00:00:00Z","body":"Please, a PR.","pull_request":{}},
			{"number":486,"title":"262K context can OOM","comments":2,"created_at":"2026-10-02T00:00:00Z","body":"## Summary\n\nOn 2x RTX 2080 Ti the host **freezes**."},
			{"number":500,"title":"Silent","comments":0,"created_at":"2026-10-02T00:00:00Z","body":"nobody answered"}]`)
	case base + "/releases/tags/v0.1.0":
		fmt.Fprint(w, `{"tag_name":"v0.1.0","published_at":"2026-09-24T18:00:00Z","body":"The first release."}`)
	case base + "/contents/src":
		fmt.Fprint(w, `[{"name":"engine.cpp","type":"file","size":90000},{"name":"core","type":"dir","size":0}]`)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	}
}

func (f *fakeGitHub) serveRaw(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	files := map[string]string{
		"/Niko1221/Strata/HEAD/AGENTS.md":                                "# For agents\n\nThe engine lives in src/core.",
		"/Niko1221/Strata/HEAD/docs/HOW_IT_WORKS.md":                     "# How does Strata work?\n\nExperts stay in RAM; the GPU keeps the hot ones.",
		"/Niko1221/Strata/HEAD/bench/results/2026-09-29-split/README.md": "# Layer split\n\n2 GPUs: 1.6x.",
		"/Niko1221/Strata/main/docs/INSTALL.md":                          "# Install\n\nRun START-HERE.bat.",
		"/Niko1221/Strata/HEAD/docs/INSTALL.md":                          "# Install\n\nRun START-HERE.bat.",
		"/Niko1221/Strata/HEAD/src/core/engine.cpp":                      strings.Repeat("x", readMaxRunes+50),
		"/Niko1221/Strata/HEAD/model.bin":                                "GGUF\x00\x01\x02",
	}
	text, ok := files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	fmt.Fprint(w, text)
}

func TestDossier(t *testing.T) {
	f := newFakeGitHub(t)
	d, err := f.client("").Dossier(context.Background(), Target{Owner: "Niko1221", Name: "Strata"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Repo != "Niko1221/Strata" {
		t.Errorf("repo %q", d.Repo)
	}
	if want := "Niko1221/Strata — Qwen3.8-Flash-Next on any consumer hardware: one-click install"; d.Title != want {
		t.Errorf("title %q, want %q", d.Title, want)
	}
	for _, want := range []string{
		"GITHUB REPOSITORY Niko1221/Strata (read from the GitHub API on 2026-10-02)\n",
		"Stars: 5576 · forks: 499 · watchers: 42 · open issues and pull requests: 107\n",
		"Languages: C++ 56%, Python 23%, Cuda 18%, CMake 1%\n",
		"License: MIT\n",
		"Created: 2026-09-24 · last push: 2026-10-02\n",
		"Topics: llm, moe\n",
		"Contributors: 2+ in total; top: Niko1221 (366 commits), helper (21 commits)\n",
		// The draft is not a release.
		"Releases: 2, the oldest listed v0.1.0 2026-09-24; latest: v0.1.35 2026-10-02, v0.1.0 2026-09-24\n",
		// Layout HTML, badges, images and comments go; the text, entities and
		// a C++ template stay; a long code block keeps its head.
		"README (may be cut off):\nStrata\n\nRun a 125-billion-parameter AI model on your own gaming PC\nNVIDIA or AMD graphics card (12 GB or more) · Windows or Linux\n",
		"Strata runs Qwen3.8-Flash-Next on a normal PC & nothing leaves it.\n",
		"line 12\n…\n```",
		"Uses std::vector<int> internally.",
		// The design doc first; the vendored llama.cpp's docs and the
		// community files are not the project's.
		"DOCS FROM THE REPOSITORY (may be cut off):\n#### docs/HOW_IT_WORKS.md\n# How does Strata work?",
		"#### AGENTS.md\n# For agents",
		"#### docs/INSTALL.md\n# Install",
		"LATEST RELEASE NOTES (v0.1.35, 2026-10-02):\nAMD on Windows no longer crashes (#468).\n",
		"RECENT COMMITS (newest first):\n- 2026-10-02 Niko1221: Engine 0.1.35: Windows AMD fix\n- 2026-10-01 Someone Else: docs: typo\n",
		// Pull requests and issues nobody answered are left out.
		"MOST DISCUSSED OPEN ISSUES:\n- #486 «262K context can OOM» (2 comments, opened 2026-10-02): ## Summary On 2x RTX 2080 Ti the host freezes.\n",
		"FILE TREE (10 files):\nAGENTS.md\nCONTRIBUTING.md\nLICENSE\nREADME.md\nbench/results/2026-09-24-final/README.md",
	} {
		if !strings.Contains(d.Text, want) {
			t.Errorf("dossier lacks %q:\n%s", want, d.Text)
		}
	}
	for _, unwanted := range []string{"shields.io", "maintainer's note", "screenshot", "<p", "**", "line 13", "secret", "v0.2.0-rc", "Add ARM", "Silent", "build.md\n#"} {
		if strings.Contains(d.Text, unwanted) {
			t.Errorf("dossier carries %q:\n%s", unwanted, d.Text)
		}
	}
	// What a reader looks at first comes first.
	order := []string{"GITHUB REPOSITORY", "README (", "DOCS FROM", "LATEST RELEASE", "RECENT COMMITS", "MOST DISCUSSED", "FILE TREE"}
	last := -1
	for _, h := range order {
		i := strings.Index(d.Text, h)
		if i < last {
			t.Errorf("%q comes before the section preceding it", h)
		}
		last = i
	}
}

// What the link opens is read and put first: a file, a directory with its
// README, a release.
func TestDossierFocus(t *testing.T) {
	cases := []struct {
		name, link, want string
	}{
		{"file", "https://github.com/Niko1221/Strata/blob/main/docs/INSTALL.md",
			"THE FILE THE LINK OPENS (docs/INSTALL.md):\n# Install\n\nRun START-HERE.bat."},
		{"directory", "https://github.com/Niko1221/Strata/tree/main/bench/results/2026-09-29-split",
			"THE DIRECTORY THE LINK OPENS (bench/results/2026-09-29-split/):\nbench/results/2026-09-29-split/README.md\n\n" +
				"bench/results/2026-09-29-split/README.md:\n# Layer split"},
		{"release", "https://github.com/Niko1221/Strata/releases/tag/v0.1.0",
			"THE RELEASE THE LINK OPENS (v0.1.0, 2026-09-24):\nThe first release."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeGitHub(t)
			d, ok, err := f.client("").DossierFor(context.Background(), c.link)
			if err != nil || !ok {
				t.Fatalf("DossierFor = %v, %v", ok, err)
			}
			i := strings.Index(d.Text, c.want)
			if i < 0 {
				t.Fatalf("dossier lacks %q:\n%s", c.want, d.Text)
			}
			if j := strings.Index(d.Text, "README (may be cut off)"); j < i {
				t.Errorf("the linked content comes after the README")
			}
		})
	}
	// The directory's README is not repeated among the docs.
	f := newFakeGitHub(t)
	d, _, _ := f.client("").DossierFor(context.Background(), cases[1].link)
	if n := strings.Count(d.Text, "# Layer split"); n != 1 {
		t.Errorf("the linked README appears %d times", n)
	}
}

func TestDossierFailures(t *testing.T) {
	t.Run("rate limit", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.rateLimited = true
		_, err := f.client("").Dossier(context.Background(), Target{Owner: "Niko1221", Name: "Strata"})
		if err == nil || !strings.Contains(err.Error(), "rate limit exhausted until 2026-09-21T") ||
			!strings.Contains(err.Error(), "GITHUB_TOKEN") {
			t.Errorf("err = %v", err)
		}
		if got := f.requested(); len(got) != 1 {
			t.Errorf("went on after the refusal: %q", got)
		}
	})
	t.Run("no such repository", func(t *testing.T) {
		f := newFakeGitHub(t)
		_, err := f.client("").Dossier(context.Background(), Target{Owner: "nobody", Name: "nothing"})
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
	t.Run("an optional section fails", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.broken["/repos/Niko1221/Strata/git/trees/main"] = true
		f.broken["/repos/Niko1221/Strata/languages"] = true
		d, err := f.client("").Dossier(context.Background(), Target{Owner: "Niko1221", Name: "Strata"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(d.Text, "FILE TREE") || strings.Contains(d.Text, "DOCS FROM") || !strings.Contains(d.Text, "Language: C++\n") ||
			!strings.Contains(d.Text, "README (may be cut off)") {
			t.Errorf("dossier:\n%s", d.Text)
		}
	})
	t.Run("not a repository link", func(t *testing.T) {
		f := newFakeGitHub(t)
		_, ok, err := f.client("").DossierFor(context.Background(), "https://example.com/post")
		if ok || err != nil || len(f.requested()) != 0 {
			t.Errorf("ok %v, err %v, requests %q", ok, err, f.requested())
		}
	})
}

// The token goes to the API, never to raw.githubusercontent.com.
func TestTokenOnlyToTheAPI(t *testing.T) {
	var apiAuth, rawAuth []string
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apiAuth = append(apiAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		http.NotFound(w, r)
	}))
	defer api.Close()
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rawAuth = append(rawAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		fmt.Fprint(w, "text")
	}))
	defer raw.Close()
	c := NewClient(" ghp_secret ", nil, WithBaseURLs(api.URL, raw.URL))
	_, _ = c.Dossier(context.Background(), Target{Owner: "o", Name: "r"})
	if _, err := c.ReadPath(context.Background(), "o/r", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(apiAuth, []string{"Bearer ghp_secret"}) || !slices.Equal(rawAuth, []string{""}) {
		t.Errorf("api auth %q, raw auth %q", apiAuth, rawAuth)
	}
}

func TestReadPath(t *testing.T) {
	f := newFakeGitHub(t)
	c := f.client("")
	ctx := context.Background()

	got, err := c.ReadPath(ctx, "Niko1221/Strata", "/docs/HOW_IT_WORKS.md")
	if err != nil || !strings.HasPrefix(got, "# How does Strata work?") {
		t.Errorf("file: %q, %v", got, err)
	}
	// A link works as the repo; a long file is cut and says so.
	got, err = c.ReadPath(ctx, "https://github.com/Niko1221/Strata", "src/core/engine.cpp")
	if err != nil || !strings.HasSuffix(got, "(the file is longer; only its beginning is shown)") || len([]rune(got)) > readMaxRunes+100 {
		t.Errorf("long file: %d runes, %v", len([]rune(got)), err)
	}
	// Not a file at raw: the contents API lists the directory.
	got, err = c.ReadPath(ctx, "Niko1221/Strata", "src")
	if want := "Directory Niko1221/Strata:/src\ncore/\nengine.cpp (90000 bytes)"; err != nil || got != want {
		t.Errorf("directory: %q, %v; want %q", got, err, want)
	}
	if _, err := c.ReadPath(ctx, "Niko1221/Strata", "model.bin"); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Errorf("binary file: %v", err)
	}
	if _, err := c.ReadPath(ctx, "Niko1221/Strata", "nope.md"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := c.ReadPath(ctx, "not a repo", "x"); err == nil {
		t.Error("a malformed repo was read")
	}
}

// fakeNext is the page fetch the Fetcher falls back to.
type fakeNext struct {
	stories []domain.Story
}

func (n *fakeNext) Fetch(ctx context.Context, s domain.Story) (domain.FetchedContent, error) {
	n.stories = append(n.stories, s)
	c := domain.FetchedContent{Comments: "alice: neat"}
	if s.URL != "" {
		c.ArticleText, c.Title = "page of "+s.URL, "Page title"
	}
	return c, nil
}

func TestFetcher(t *testing.T) {
	f := newFakeGitHub(t)
	next := &fakeNext{}
	fe := NewFetcher(f.client(""), next, nil)
	ctx := context.Background()

	// A repository: the dossier, and the discussion from the page fetch.
	story := domain.Story{ExternalID: "1", URL: "https://github.com/Niko1221/Strata", DiscussURL: "https://news.ycombinator.com/item?id=1"}
	c, err := fe.Fetch(ctx, story)
	if err != nil {
		t.Fatal(err)
	}
	if c.Repo != "Niko1221/Strata" || !strings.HasPrefix(c.ArticleText, "GITHUB REPOSITORY Niko1221/Strata") ||
		c.Comments != "alice: neat" || !strings.HasPrefix(c.Title, "Niko1221/Strata — ") {
		t.Errorf("content %+v", c)
	}
	if len(next.stories) != 1 || next.stories[0].URL != "" || next.stories[0].DiscussURL != story.DiscussURL {
		t.Errorf("page fetch asked for %+v, want the discussion alone", next.stories)
	}

	// A link on demand has no discussion: nothing else is fetched.
	next.stories = nil
	if _, err := fe.Fetch(ctx, domain.Story{URL: "https://github.com/Niko1221/Strata"}); err != nil || len(next.stories) != 0 {
		t.Errorf("err %v, page fetches %+v", err, next.stories)
	}

	// Anything else, and a repository the API refuses, is the page fetch's.
	f.rateLimited = true
	for _, link := range []string{"https://example.com/post", "https://github.com/Niko1221/Strata"} {
		next.stories = nil
		c, err := fe.Fetch(ctx, domain.Story{URL: link})
		if err != nil || c.ArticleText != "page of "+link || c.Repo != "" || len(next.stories) != 1 {
			t.Errorf("%s: content %+v, err %v", link, c, err)
		}
	}
}

func TestPickDocs(t *testing.T) {
	entries := []treeEntry{
		{Path: "README.md", Type: "blob"},
		{Path: "LICENSE.md", Type: "blob"},
		{Path: "CODE_OF_CONDUCT.md", Type: "blob"},
		{Path: "CHANGELOG.md", Type: "blob"},
		{Path: "CLAUDE.md", Type: "blob"},
		{Path: "ARCHITECTURE.md", Type: "blob"},
		{Path: "docs/usage.md", Type: "blob"},
		{Path: "docs/design/storage.md", Type: "blob"},
		{Path: "node_modules/x/README.md", Type: "blob"},
		{Path: ".github/ISSUE_TEMPLATE/bug.md", Type: "blob"},
		{Path: "src/main.go", Type: "blob"},
		{Path: "huge.md", Type: "blob", Size: maxFileBytes + 1},
	}
	got := pickDocs(entries)
	want := []string{"ARCHITECTURE.md", "CLAUDE.md", "docs/design/storage.md", "docs/usage.md", "CHANGELOG.md"}
	if !slices.Equal(got, want) {
		t.Errorf("pickDocs = %q, want %q", got, want)
	}
}

func TestTreeSummaryLargeRepository(t *testing.T) {
	var entries []treeEntry
	for i := range 120 {
		entries = append(entries, treeEntry{Path: fmt.Sprintf("src/kernels/k%03d.cu", i), Type: "blob"})
	}
	for i := range 40 {
		entries = append(entries, treeEntry{Path: fmt.Sprintf("third_party/llama.cpp/f%02d.c", i), Type: "blob"})
	}
	entries = append(entries,
		treeEntry{Path: "README.md", Type: "blob"},
		treeEntry{Path: "docs/HOW_IT_WORKS.md", Type: "blob"},
		treeEntry{Path: "python/pyproject.toml", Type: "blob"},
		treeEntry{Path: "third_party/llama.cpp/README.md", Type: "blob"},
	)
	got := treeSummary(entries, true)
	want := "FILE TREE (164 files; GitHub cut the listing short, the repository has more; directories with their file counts):\n" +
		"README.md\n" +
		"src/ (120 files)\n  src/kernels/ (120)\n" +
		"third_party/ (41 files)\n  third_party/llama.cpp/ (41)\n" +
		"docs/ (1 files)\n" +
		"python/ (1 files)\n" +
		"Docs and manifests deeper in the tree:\ndocs/HOW_IT_WORKS.md\npython/pyproject.toml"
	if got != want {
		t.Errorf("treeSummary:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestLanguageSplit(t *testing.T) {
	got := languageSplit(map[string]int64{"Go": 700, "C": 100, "Shell": 50, "Make": 50, "HTML": 40, "CSS": 30, "Perl": 20, "Awk": 10})
	if want := "Go 70%, C 10%, Make 5%, Shell 5%, HTML 4%, CSS 3%, other 3%"; got != want {
		t.Errorf("languageSplit = %q, want %q", got, want)
	}
	if got := languageSplit(nil); got != "" {
		t.Errorf("no languages: %q", got)
	}
}

func TestCleanMarkdown(t *testing.T) {
	in := "<p align=\"center\"><img src=\"a.png\"></p>\r\n\r\n\r\n\r\n" +
		"| Size | Speed |\n| --- | ---: |\n| **Q2_0** | 93 tokens/s |\n\n" +
		"<table><tr><td>left</td><td>right</td></tr></table>\n" +
		"See [docs](docs/A.md) and [the (old) page](https://x.example/a_(b)).\n" +
		"~~~\nfn main<T>() {}\n~~~"
	want := "| Size | Speed |\n| --- | ---: |\n| Q2_0 | 93 tokens/s |\n\n" +
		"left right\n\n" +
		"See docs and the (old) page.\n" +
		"~~~\nfn main<T>() {}\n~~~"
	if got := cleanMarkdown(in); got != want {
		t.Errorf("cleanMarkdown:\n%q\nwant:\n%q", got, want)
	}
}
