package github

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Budgets of the dossier, in runes. The whole stays under ~26 000 runes
// (~8k tokens): the summarizer reads it in one call, and every section call
// of a deep dive carries it.
const (
	readmeMaxRunes       = 10000
	focusMaxRunes        = 6000
	docMaxRunes          = 2500
	maxDocs              = 3
	treeMaxRunes         = 3500
	releaseNotesMaxRunes = 1500
	issueBodyMaxRunes    = 300
	commitLineMaxRunes   = 120
	maxIssues            = 5
	maxCommits           = 10
	maxContributorsShown = 6
	maxReleasesShown     = 5
	maxLanguagesShown    = 6
	// fullListingFiles: a tree this small is listed file by file; a larger
	// one is summarised by directory (treeSummary).
	fullListingFiles = 150
	// codeBlockMaxLines keeps a README's install snippets and drops the rest
	// of a long code block.
	codeBlockMaxLines = 12
)

// Dossier is a repository as the models read it.
type Dossier struct {
	// Repo is "owner/name" as GitHub names it now (a renamed repository
	// answers under its new name).
	Repo string
	// Title is the repository's name and the first sentence of its
	// description: the headline a link to it lacks.
	Title string
	// Text is the dossier itself, plain text with an upper-case heading per
	// section.
	Text string
}

type repoInfo struct {
	FullName    string `json:"full_name"`
	Description string `json:"description"`
	Homepage    string `json:"homepage"`
	Stars       int    `json:"stargazers_count"`
	Forks       int    `json:"forks_count"`
	Watchers    int    `json:"subscribers_count"`
	OpenIssues  int    `json:"open_issues_count"`
	Language    string `json:"language"`
	License     *struct {
		SPDX string `json:"spdx_id"`
		Name string `json:"name"`
	} `json:"license"`
	Topics        []string  `json:"topics"`
	CreatedAt     time.Time `json:"created_at"`
	PushedAt      time.Time `json:"pushed_at"`
	DefaultBranch string    `json:"default_branch"`
	Archived      bool      `json:"archived"`
	Fork          bool      `json:"fork"`
	Parent        *struct {
		FullName string `json:"full_name"`
	} `json:"parent"`
}

type release struct {
	Tag         string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
}

type commit struct {
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string    `json:"name"`
			Date time.Time `json:"date"`
		} `json:"author"`
	} `json:"commit"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
}

type contributor struct {
	Login         string `json:"login"`
	Contributions int    `json:"contributions"`
	Type          string `json:"type"`
}

type issue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	Comments    int       `json:"comments"`
	CreatedAt   time.Time `json:"created_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"` // "blob" | "tree" | "commit" (a submodule)
	Size int64  `json:"size"`
}

// DossierFor is Dossier for a link: ok is false, and nothing is fetched,
// when the link does not point into a repository (ParseURL).
func (c *Client) DossierFor(ctx context.Context, rawURL string) (Dossier, bool, error) {
	t, ok := ParseURL(rawURL)
	if !ok {
		return Dossier{}, false, nil
	}
	d, err := c.Dossier(ctx, t)
	return d, err == nil, err
}

// Dossier reads the repository t points into. Only the repository's own
// record is required: it fails with an error wrapping ErrNotFound for a
// repository GitHub does not show, and with the API's refusal (the rate
// limit) when that call is refused. Every other section is left out when its
// call fails, which is logged.
func (c *Client) Dossier(ctx context.Context, t Target) (Dossier, error) {
	base := "/repos/" + url.PathEscape(t.Owner) + "/" + url.PathEscape(t.Name)
	var info repoInfo
	if _, err := c.getJSON(ctx, base, nil, &info); err != nil {
		return Dossier{}, err
	}
	name := info.FullName
	if name == "" {
		name = t.Repo()
	}
	owner, repo, _ := strings.Cut(name, "/")
	var skipped []string
	ok := func(section string, err error) bool {
		if err != nil {
			if ctx.Err() == nil {
				skipped = append(skipped, section+": "+err.Error())
			}
			return false
		}
		return true
	}

	var langs map[string]int64
	_, err := c.getJSON(ctx, base+"/languages", nil, &langs)
	ok("languages", err)

	var people []contributor
	h, err := c.getJSON(ctx, base+"/contributors", url.Values{"per_page": {"100"}}, &people)
	morePeople := ok("contributors", err) && hasNextPage(h)

	var rels []release
	h, err = c.getJSON(ctx, base+"/releases", url.Values{"per_page": {"100"}}, &rels)
	moreRels := ok("releases", err) && hasNextPage(h)
	rels = published(rels)

	var b strings.Builder
	writeHeader(&b, info, name, langs, people, morePeople, rels, moreRels, c.now())

	var tree struct {
		Tree      []treeEntry `json:"tree"`
		Truncated bool        `json:"truncated"`
	}
	treeOK := false
	if info.DefaultBranch != "" {
		_, err = c.getJSON(ctx, base+"/git/trees/"+url.PathEscape(info.DefaultBranch), url.Values{"recursive": {"1"}}, &tree)
		treeOK = ok("tree", err)
	}

	// What the link itself opens comes first: it is what the story is about.
	focusPath := ""
	switch {
	case t.Blob && t.Path != "":
		text, cut, err := c.rawFile(ctx, owner, repo, t.Ref, t.Path)
		if ok("linked file", err) {
			focusPath = t.Path
			fmt.Fprintf(&b, "\nTHE FILE THE LINK OPENS (%s%s):\n%s\n", t.Path, cutNote(cut), truncateRunes(text, focusMaxRunes))
		}
	case t.Path != "" && treeOK:
		if listing := dirListing(tree.Tree, t.Path); listing != "" {
			fmt.Fprintf(&b, "\nTHE DIRECTORY THE LINK OPENS (%s/):\n%s\n", strings.Trim(t.Path, "/"), listing)
			if readme := dirReadme(tree.Tree, t.Path); readme != "" {
				text, cut, err := c.rawFile(ctx, owner, repo, "", readme)
				if ok("linked directory's README", err) {
					focusPath = readme
					fmt.Fprintf(&b, "\n%s%s:\n%s\n", readme, cutNote(cut), truncateRunes(cleanMarkdown(text), focusMaxRunes))
				}
			}
		}
	case t.Tag != "":
		var r release
		_, err := c.getJSON(ctx, base+"/releases/tags/"+url.PathEscape(t.Tag), nil, &r)
		if ok("linked release", err) {
			fmt.Fprintf(&b, "\nTHE RELEASE THE LINK OPENS (%s, %s):\n%s\n", r.Tag, day(r.PublishedAt),
				truncateRunes(cleanMarkdown(r.Body), focusMaxRunes))
		}
	}

	readme, _, err := c.get(ctx, base+"/readme", nil, "application/vnd.github.raw", maxFileBytes)
	if ok("README", err) {
		fmt.Fprintf(&b, "\nREADME (may be cut off):\n%s\n", truncateRunes(cleanMarkdown(string(readme)), readmeMaxRunes))
	} else if errors.Is(err, ErrNotFound) {
		b.WriteString("\nREADME: the repository has none.\n")
	}

	if treeOK {
		var docs []string
		for _, p := range pickDocs(tree.Tree) {
			if len(docs) == maxDocs {
				break
			}
			if p == focusPath {
				continue
			}
			text, _, err := c.rawFile(ctx, owner, repo, "", p)
			if !ok("doc "+p, err) {
				continue
			}
			if text = strings.TrimSpace(cleanMarkdown(text)); text != "" {
				docs = append(docs, fmt.Sprintf("#### %s\n%s", p, truncateRunes(text, docMaxRunes)))
			}
		}
		if len(docs) > 0 {
			fmt.Fprintf(&b, "\nDOCS FROM THE REPOSITORY (may be cut off):\n%s\n", strings.Join(docs, "\n\n"))
		}
	}

	if len(rels) > 0 && strings.TrimSpace(rels[0].Body) != "" && t.Tag == "" {
		fmt.Fprintf(&b, "\nLATEST RELEASE NOTES (%s, %s):\n%s\n", rels[0].Tag, day(rels[0].PublishedAt),
			truncateRunes(cleanMarkdown(rels[0].Body), releaseNotesMaxRunes))
	}

	var commits []commit
	_, err = c.getJSON(ctx, base+"/commits", url.Values{"per_page": {fmt.Sprint(maxCommits)}}, &commits)
	if ok("commits", err) && len(commits) > 0 {
		b.WriteString("\nRECENT COMMITS (newest first):\n")
		for _, cm := range commits {
			who := cm.Commit.Author.Name
			if cm.Author != nil && cm.Author.Login != "" {
				who = cm.Author.Login
			}
			msg, _, _ := strings.Cut(strings.TrimSpace(cm.Commit.Message), "\n")
			fmt.Fprintf(&b, "- %s %s: %s\n", day(cm.Commit.Author.Date), who, truncateRunes(msg, commitLineMaxRunes))
		}
	}

	var issues []issue
	_, err = c.getJSON(ctx, base+"/issues", url.Values{
		"state": {"open"}, "sort": {"comments"}, "direction": {"desc"}, "per_page": {"20"},
	}, &issues)
	if ok("issues", err) {
		var lines []string
		for _, is := range issues {
			if is.PullRequest != nil || is.Comments == 0 {
				continue
			}
			if len(lines) == maxIssues {
				break
			}
			line := fmt.Sprintf("- #%d «%s» (%d comments, opened %s)", is.Number, strings.TrimSpace(is.Title), is.Comments, day(is.CreatedAt))
			if body := oneLine(cleanMarkdown(is.Body)); body != "" {
				line += ": " + truncateRunes(body, issueBodyMaxRunes)
			}
			lines = append(lines, line)
		}
		if len(lines) > 0 {
			fmt.Fprintf(&b, "\nMOST DISCUSSED OPEN ISSUES:\n%s\n", strings.Join(lines, "\n"))
		}
	}

	if treeOK {
		fmt.Fprintf(&b, "\n%s\n", treeSummary(tree.Tree, tree.Truncated))
	}

	if len(skipped) > 0 {
		c.logger.Info("github: dossier sections left out", "repo", name, "skipped", skipped)
	}
	return Dossier{Repo: name, Title: title(name, info.Description), Text: strings.TrimSpace(b.String())}, nil
}

// writeHeader is the dossier's first block: the repository's record, the
// language split, who wrote it and how often it ships.
func writeHeader(b *strings.Builder, info repoInfo, name string, langs map[string]int64, people []contributor,
	morePeople bool, rels []release, moreRels bool, now time.Time) {
	fmt.Fprintf(b, "GITHUB REPOSITORY %s (read from the GitHub API on %s)\n", name, day(now))
	if d := strings.TrimSpace(info.Description); d != "" {
		fmt.Fprintf(b, "Description: %s\n", d)
	}
	if hp := strings.TrimSpace(info.Homepage); hp != "" {
		fmt.Fprintf(b, "Homepage: %s\n", hp)
	}
	fmt.Fprintf(b, "Stars: %d · forks: %d · watchers: %d · open issues and pull requests: %d\n",
		info.Stars, info.Forks, info.Watchers, info.OpenIssues)
	if l := languageSplit(langs); l != "" {
		fmt.Fprintf(b, "Languages: %s\n", l)
	} else if info.Language != "" {
		fmt.Fprintf(b, "Language: %s\n", info.Language)
	}
	switch {
	case info.License == nil:
		b.WriteString("License: none stated\n")
	case info.License.SPDX != "" && info.License.SPDX != "NOASSERTION":
		fmt.Fprintf(b, "License: %s\n", info.License.SPDX)
	default:
		fmt.Fprintf(b, "License: %s\n", info.License.Name)
	}
	fmt.Fprintf(b, "Created: %s · last push: %s\n", day(info.CreatedAt), day(info.PushedAt))
	if len(info.Topics) > 0 {
		fmt.Fprintf(b, "Topics: %s\n", strings.Join(info.Topics, ", "))
	}
	if info.Fork {
		parent := "another repository"
		if info.Parent != nil && info.Parent.FullName != "" {
			parent = info.Parent.FullName
		}
		fmt.Fprintf(b, "A fork of %s\n", parent)
	}
	if info.Archived {
		b.WriteString("Archived: read-only, no longer maintained\n")
	}
	if len(people) > 0 {
		var shown []string
		for _, p := range people {
			if len(shown) == maxContributorsShown {
				break
			}
			shown = append(shown, fmt.Sprintf("%s (%d commits)", p.Login, p.Contributions))
		}
		count := fmt.Sprint(len(people))
		if morePeople {
			count += "+"
		}
		fmt.Fprintf(b, "Contributors: %s in total; top: %s\n", count, strings.Join(shown, ", "))
	}
	if len(rels) == 0 {
		b.WriteString("Releases: none\n")
	} else {
		var shown []string
		for _, r := range rels[:min(len(rels), maxReleasesShown)] {
			tag := r.Tag
			if r.Prerelease {
				tag += " (pre-release)"
			}
			shown = append(shown, tag+" "+day(r.PublishedAt))
		}
		count := fmt.Sprint(len(rels))
		if moreRels {
			count += "+"
		}
		oldest := rels[len(rels)-1]
		fmt.Fprintf(b, "Releases: %s, the oldest listed %s %s; latest: %s\n", count, oldest.Tag, day(oldest.PublishedAt),
			strings.Join(shown, ", "))
	}
}

// published drops drafts (the API lists them only to the owner, but a token
// of the owner would show them) and keeps the newest first.
func published(rels []release) []release {
	out := rels[:0]
	for _, r := range rels {
		if !r.Draft && !r.PublishedAt.IsZero() {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PublishedAt.After(out[j].PublishedAt) })
	return out
}

// languageSplit renders the languages endpoint as shares of the code:
// "C++ 55%, Python 24%, Cuda 19%, other 2%".
func languageSplit(langs map[string]int64) string {
	type lang struct {
		name  string
		bytes int64
	}
	var all []lang
	var total int64
	for n, v := range langs {
		all = append(all, lang{n, v})
		total += v
	}
	if total == 0 {
		return ""
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].bytes != all[j].bytes {
			return all[i].bytes > all[j].bytes
		}
		return all[i].name < all[j].name
	})
	var parts []string
	var shown int64
	for _, l := range all {
		pct := l.bytes * 100 / total
		if len(parts) == maxLanguagesShown || pct == 0 {
			break
		}
		parts = append(parts, fmt.Sprintf("%s %d%%", l.name, pct))
		shown += l.bytes
	}
	if rest := (total - shown) * 100 / total; rest > 0 {
		parts = append(parts, fmt.Sprintf("other %d%%", rest))
	}
	return strings.Join(parts, ", ")
}

// title is the repository's headline: its name and the first sentence of
// its description, short enough for a post's bold line.
func title(name, description string) string {
	d := strings.TrimSpace(description)
	if d == "" {
		return name
	}
	if i := strings.Index(d, ". "); i > 0 {
		d = d[:i]
	}
	d = strings.TrimRight(d, ". ")
	if r := []rune(d); len(r) > 110 {
		d = strings.TrimSpace(string(r[:110])) + "…"
	}
	return name + " — " + d
}

// --- the file tree ---

// treeSummary renders the tree: every file of a small repository, the
// directories with their file counts and the docs and manifests of a large
// one. It is the summarizer's map for read_repo_file and tells a reader
// where the code is (a third_party/llama.cpp says what the engine is built
// on).
func treeSummary(entries []treeEntry, truncated bool) string {
	var files []string
	for _, e := range entries {
		if e.Type == "blob" || e.Type == "commit" {
			files = append(files, e.Path)
		}
	}
	sort.Strings(files)
	note := ""
	if truncated {
		note = "; GitHub cut the listing short, the repository has more"
	}
	var b strings.Builder
	if len(files) <= fullListingFiles {
		fmt.Fprintf(&b, "FILE TREE (%d files%s):\n", len(files), note)
		for _, f := range files {
			b.WriteString(f + "\n")
		}
		return truncateRunes(strings.TrimSpace(b.String()), treeMaxRunes)
	}

	fmt.Fprintf(&b, "FILE TREE (%d files%s; directories with their file counts):\n", len(files), note)
	top := map[string]int{}
	sub := map[string]map[string]int{}
	var rootFiles []string
	for _, f := range files {
		parts := strings.Split(f, "/")
		if len(parts) == 1 {
			rootFiles = append(rootFiles, f)
			continue
		}
		top[parts[0]]++
		if len(parts) > 2 {
			if sub[parts[0]] == nil {
				sub[parts[0]] = map[string]int{}
			}
			sub[parts[0]][parts[1]]++
		}
	}
	for _, f := range rootFiles[:min(len(rootFiles), 40)] {
		b.WriteString(f + "\n")
	}
	if len(rootFiles) > 40 {
		fmt.Fprintf(&b, "… and %d more files at the top level\n", len(rootFiles)-40)
	}
	for _, dir := range sortedByCount(top) {
		fmt.Fprintf(&b, "%s/ (%d files)\n", dir, top[dir])
		subs := sortedByCount(sub[dir])
		for _, s := range subs[:min(len(subs), 8)] {
			fmt.Fprintf(&b, "  %s/%s/ (%d)\n", dir, s, sub[dir][s])
		}
		if len(subs) > 8 {
			fmt.Fprintf(&b, "  … and %d more directories\n", len(subs)-8)
		}
	}
	var notable []string
	for _, f := range files {
		if strings.Contains(f, "/") && isNotable(f) {
			notable = append(notable, f)
		}
	}
	if len(notable) > 0 {
		b.WriteString("Docs and manifests deeper in the tree:\n")
		for _, f := range notable[:min(len(notable), 40)] {
			b.WriteString(f + "\n")
		}
		if len(notable) > 40 {
			fmt.Fprintf(&b, "… and %d more\n", len(notable)-40)
		}
	}
	return truncateRunes(strings.TrimSpace(b.String()), treeMaxRunes)
}

// sortedByCount orders the keys of m by count, largest first.
func sortedByCount(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

var manifests = map[string]bool{
	"package.json": true, "cargo.toml": true, "go.mod": true, "pyproject.toml": true, "setup.py": true,
	"requirements.txt": true, "cmakelists.txt": true, "makefile": true, "dockerfile": true, "build.gradle": true,
	"pom.xml": true, "gemfile": true, "composer.json": true, "mix.exs": true, "build.zig": true, "meson.build": true,
}

// isNotable is a file worth naming in a summarised tree: a doc or a build
// manifest, outside vendored and generated code.
func isNotable(p string) bool {
	if inNoiseDir(p) || strings.Count(p, "/") > 3 {
		return false
	}
	base := strings.ToLower(path.Base(p))
	return isDoc(base) || manifests[base]
}

func isDoc(base string) bool {
	switch path.Ext(base) {
	case ".md", ".markdown", ".rst":
		return true
	}
	return false
}

// inNoiseDir is vendored, generated or tooling content: its docs describe
// someone else's project.
func inNoiseDir(p string) bool {
	for _, d := range strings.Split(strings.ToLower(path.Dir(p)), "/") {
		switch d {
		case "node_modules", "vendor", "third_party", "third-party", "thirdparty", "external", "extern", "deps",
			".github", ".gitlab", ".circleci", "dist", "build", "target", "site-packages", "testdata", "fixtures":
			return true
		}
	}
	return false
}

// dirListing lists the direct children of dir, a directory's own file count
// after its name.
func dirListing(entries []treeEntry, dir string) string {
	dir = strings.Trim(dir, "/") + "/"
	files := map[string]bool{}
	dirs := map[string]int{}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Path, dir)
		if !ok || rest == "" || e.Type == "tree" {
			continue
		}
		if first, _, deeper := strings.Cut(rest, "/"); deeper {
			dirs[first]++
		} else {
			files[first] = true
		}
	}
	var lines []string
	for _, d := range sortedByCount(dirs) {
		lines = append(lines, fmt.Sprintf("%s%s/ (%d files)", dir, d, dirs[d]))
	}
	var names []string
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		lines = append(lines, dir+f)
	}
	return truncateRunes(strings.Join(lines, "\n"), treeMaxRunes)
}

// dirReadme is the README directly inside dir, "" when there is none.
func dirReadme(entries []treeEntry, dir string) string {
	dir = strings.Trim(dir, "/") + "/"
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Path, dir)
		if ok && e.Type == "blob" && !strings.Contains(rest, "/") && strings.HasPrefix(strings.ToLower(rest), "readme") {
			return e.Path
		}
	}
	return ""
}

// docKeywords mark a doc that explains how the project works or what backs
// its claims, the things a README's pitch leaves out.
var docKeywords = []string{
	"architecture", "design", "internals", "how-it-works", "how_it_works", "overview", "benchmark", "bench",
	"performance", "perf", "results", "limitations", "faq", "hardware", "requirements", "technical",
	"whitepaper", "paper", "report", "models", "evaluation", "eval", "comparison",
}

// pickDocs ranks the repository's docs for the dossier: the ones whose name
// says they explain the design or the evidence (an ARCHITECTURE.md, a
// benchmark write-up), then an AGENTS.md or CLAUDE.md (written to brief a
// newcomer on the codebase), then the rest of docs/; shallow before deep,
// and newest first among dated siblings (bench/results/2026-09-29-… before
// …/2026-09-24-…). The root README, licences and community files are not
// docs here.
func pickDocs(entries []treeEntry) []string {
	type cand struct {
		path  string
		score int
	}
	var cands []cand
	for _, e := range entries {
		if e.Type != "blob" || inNoiseDir(e.Path) || e.Size > maxFileBytes {
			continue
		}
		lower := strings.ToLower(e.Path)
		base := path.Base(lower)
		if !isDoc(base) {
			continue
		}
		stem := strings.TrimSuffix(base, path.Ext(base))
		depth := strings.Count(lower, "/")
		if depth == 0 {
			switch {
			case stem == "readme", strings.HasPrefix(stem, "license"), strings.HasPrefix(stem, "code_of_conduct"),
				strings.HasPrefix(stem, "contributing"), stem == "security", stem == "support", stem == "authors",
				stem == "funding":
				continue
			}
		}
		score := -depth
		for _, k := range docKeywords {
			if strings.Contains(stem, k) {
				score += 4
				break
			}
		}
		dir := path.Dir(lower)
		for _, k := range docKeywords {
			if dir != "." && strings.Contains(dir, k) {
				score += 2
				break
			}
		}
		switch {
		case stem == "agents" || stem == "claude":
			score += 3
		case stem == "readme":
			score++
		case strings.HasPrefix(stem, "changelog") || stem == "history" || stem == "news":
			score++
		}
		if strings.HasPrefix(lower, "docs/") || strings.HasPrefix(lower, "doc/") {
			score += 2
		}
		if score > 0 {
			cands = append(cands, cand{e.Path, score})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].path > cands[j].path
	})
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.path)
	}
	return out
}

// --- text ---

var (
	mdCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)
	// A badge: an image wrapped in a link.
	mdBadgeRe = regexp.MustCompile(`\[!\[[^\]]*\]\([^)]*\)\]\([^)]*\)`)
	mdImageRe = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	// A link keeps its text; its target may hold one level of parentheses.
	mdLinkRe = regexp.MustCompile(`\[([^\]]+)\]\((?:[^()\s]|\([^()]*\))*\)`)
	// The HTML a README uses for layout. Only these tags are stripped, so
	// a "vector<int>" in prose survives.
	htmlBreakRe = regexp.MustCompile(`(?i)(?:<\s*(?:br|hr)\s*/?>|</\s*(?:p|div|tr|h[1-6]|li|table|thead|tbody|details|summary|blockquote|pre)\s*>)\n?`)
	htmlCellRe  = regexp.MustCompile(`(?i)</\s*t[dh]\s*>`)
	htmlTagRe   = regexp.MustCompile(`(?i)</?\s*(?:a|p|div|span|img|h[1-6]|table|thead|tbody|tr|td|th|sub|sup|b|i|em|strong|code|pre|details|summary|picture|source|video|ul|ol|li|center|kbd|blockquote|font|small|big|u|s|del|ins|figure|figcaption|section|article|nav|header|footer|svg|path|g|align)\b[^>]*>`)
	spaceRunRe  = regexp.MustCompile(`[ \t\x{a0}]+`)
	blankRunRe  = regexp.MustCompile(`\n{3,}`)
)

// cleanMarkdown turns a README, doc, release note or issue into plain text
// a model reads without waste: comments, images and badges go, layout HTML
// is reduced to its text and line breaks, a link keeps its text, bold marks
// go (the summary must not copy them), and each fenced code block keeps its
// first codeBlockMaxLines lines. Headings, lists and tables stay.
func cleanMarkdown(md string) string {
	md = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(md)
	var out []string
	inCode, codeLines := false, 0
	var prose []string
	flush := func() {
		if len(prose) > 0 {
			out = append(out, cleanProse(strings.Join(prose, "\n")))
			prose = prose[:0]
		}
	}
	for _, line := range strings.Split(md, "\n") {
		fence := strings.HasPrefix(strings.TrimSpace(line), "```") || strings.HasPrefix(strings.TrimSpace(line), "~~~")
		switch {
		case fence && !inCode:
			flush()
			inCode, codeLines = true, 0
			out = append(out, strings.TrimSpace(line))
		case fence && inCode:
			if codeLines > codeBlockMaxLines {
				out = append(out, "…")
			}
			inCode = false
			out = append(out, strings.TrimSpace(line))
		case inCode:
			codeLines++
			if codeLines <= codeBlockMaxLines {
				out = append(out, strings.TrimRight(line, " \t"))
			}
		default:
			prose = append(prose, line)
		}
	}
	flush()
	return strings.TrimSpace(blankRunRe.ReplaceAllString(strings.Join(out, "\n"), "\n\n"))
}

func cleanProse(s string) string {
	s = mdCommentRe.ReplaceAllString(s, "")
	s = mdBadgeRe.ReplaceAllString(s, "")
	s = mdImageRe.ReplaceAllString(s, "")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = htmlBreakRe.ReplaceAllString(s, "\n")
	s = htmlCellRe.ReplaceAllString(s, " ")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "**", "")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(spaceRunRe.ReplaceAllString(l, " "), " ")
	}
	return blankRunRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
}

// oneLine joins text into a single line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// truncateRunes cuts s to n runes and marks the cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n])) + " …[cut]"
}

func cutNote(cut bool) string {
	if cut {
		return "; cut off"
	}
	return ""
}

func day(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.UTC().Format("2006-01-02")
}
