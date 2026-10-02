// Package github reads a GitHub repository for the summarizer and the deep
// dive. A link to a repository is not an article: what Tavily extracts from
// its page is GitHub's navigation around a README cut at 15 000 bytes, and a
// summary written from that retells the README's pitch — the claims, never
// what backs them. The dossier is what a reviewer looks at instead: the
// metadata, the README, the layout of the code, the docs and benchmark
// write-ups, the releases, the commits and the most discussed issues, as
// plain text, read through the GitHub API.
package github

import (
	"net/url"
	"strings"
)

// Target is what a github.com link points at inside a repository.
type Target struct {
	Owner, Name string
	// Ref is the branch, tag or commit of a tree/blob link; "" for the
	// default branch.
	Ref string
	// Path is the file (Blob) or directory a tree/blob link opens; "" for
	// the repository itself.
	Path string
	Blob bool
	// Tag is the release a /releases/tag/<tag> link opens.
	Tag string
}

// Repo is "owner/name".
func (t Target) Repo() string { return t.Owner + "/" + t.Name }

// reservedOwners are GitHub's own top-level pages, which look like an owner
// in a URL but are no account. The list need not be complete: a repository
// the API does not know is a fallback to the page fetch, not an error.
var reservedOwners = map[string]bool{
	"about": true, "account": true, "apps": true, "blog": true, "codespaces": true, "collections": true,
	"contact": true, "customer-stories": true, "dashboard": true, "enterprise": true, "events": true,
	"explore": true, "features": true, "github-copilot": true, "home": true, "issues": true, "join": true,
	"login": true, "logout": true, "marketplace": true, "new": true, "notifications": true, "orgs": true,
	"organizations": true, "premium-support": true, "pricing": true, "pulls": true, "readme": true,
	"resources": true, "search": true, "security": true, "settings": true, "signup": true, "site": true,
	"solutions": true, "sponsors": true, "team": true, "topics": true, "trending": true, "users": true,
}

// repoPages are the sub-pages of a repository that still mean "this
// repository". Everything else under it — an issue, a pull request, a
// discussion, a commit, a wiki page — is an article of its own, which the
// page fetch reads better than a dossier of the whole repository would.
var repoPages = map[string]bool{
	"tree": true, "blob": true, "releases": true, "tags": true, "stargazers": true, "forks": true,
	"network": true, "graphs": true, "pulse": true, "activity": true, "branches": true,
}

// ParseURL recognises a link into a GitHub repository: the repository
// itself, a file or directory in it, its releases. ok is false for anything
// else: other hosts, gists, user pages, GitHub's own pages, and issues, pull
// requests, discussions and commits (see repoPages).
func ParseURL(raw string) (Target, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return Target{}, false
	}
	switch strings.ToLower(u.Hostname()) {
	case "github.com", "www.github.com":
	default:
		return Target{}, false
	}
	var parts []string
	for _, p := range strings.Split(u.Path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) < 2 || reservedOwners[strings.ToLower(parts[0])] {
		return Target{}, false
	}
	t := Target{Owner: parts[0], Name: strings.TrimSuffix(parts[1], ".git")}
	if !validName(t.Owner) || !validName(t.Name) {
		return Target{}, false
	}
	rest := parts[2:]
	if len(rest) == 0 {
		return t, true
	}
	if !repoPages[rest[0]] {
		return Target{}, false
	}
	switch rest[0] {
	case "tree", "blob":
		// A ref with a slash in it ("release/1.2") cannot be told from the
		// path that follows; the first segment is taken as the ref, and a
		// path that then does not exist only loses the focus section.
		if len(rest) >= 2 {
			t.Ref = rest[1]
		}
		if len(rest) >= 3 {
			t.Path = strings.Join(rest[2:], "/")
			t.Blob = rest[0] == "blob"
		}
	case "releases":
		if len(rest) >= 3 && rest[1] == "tag" {
			t.Tag = strings.Join(rest[2:], "/")
		}
	}
	return t, true
}

// validName is what GitHub allows in an owner or repository name: letters,
// digits, '-', '_' and '.', and not "." or "..".
func validName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 100 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}
