package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAPIBase = "https://api.github.com"
	defaultRawBase = "https://raw.githubusercontent.com"
	userAgent      = "hackernews-summarizator"
	// maxJSONBytes bounds one API answer. The largest is a recursive tree:
	// GitHub cuts it at 100 000 entries (~7 MB), and a repository that big
	// gets its listing summarised anyway, so an answer over the bound only
	// loses the tree.
	maxJSONBytes = 8 << 20
	// maxFileBytes bounds a file read through raw.githubusercontent.com: the
	// models are shown a few thousand runes of it at most.
	maxFileBytes = 256 << 10
)

// ErrNotFound is returned for a repository, file or directory GitHub does
// not have (or does not show: a private repository answers 404 too).
var ErrNotFound = errors.New("github: not found")

// Client reads public repositories through the GitHub REST API and
// raw.githubusercontent.com. Without a token the API allows 60 requests an
// hour per IP, which a dossier spends 8 or 9 of; files are read through raw,
// which that limit does not count.
type Client struct {
	token   string
	apiBase string
	rawBase string
	http    *http.Client
	logger  *slog.Logger
	now     func() time.Time
}

// Option adjusts a Client built by NewClient.
type Option func(*Client)

// WithBaseURLs points the client at other API and raw origins (an httptest
// server). A trailing slash is ignored; "" keeps the default.
func WithBaseURLs(api, raw string) Option {
	return func(c *Client) {
		if api = strings.TrimRight(api, "/"); api != "" {
			c.apiBase = api
		}
		if raw = strings.TrimRight(raw, "/"); raw != "" {
			c.rawBase = raw
		}
	}
}

// NewClient builds the client. token is optional (GITHUB_TOKEN): with one
// the API allows 5 000 requests an hour instead of 60.
func NewClient(token string, logger *slog.Logger, opts ...Option) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	c := &Client{
		token:   strings.TrimSpace(token),
		apiBase: defaultAPIBase,
		rawBase: defaultRawBase,
		http:    &http.Client{Timeout: 20 * time.Second},
		logger:  logger,
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// apiError is an answer the API refused with.
type apiError struct {
	path   string
	status int
	msg    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("github %s: %d %s", e.path, e.status, e.msg)
}

// get sends a GET to the API and returns the body. accept "" asks for JSON.
// The header is returned for the pagination links.
func (c *Client) get(ctx context.Context, path string, query url.Values, accept string, limit int64) ([]byte, http.Header, error) {
	u := c.apiBase + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", userAgent)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("github %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("github %s: read: %w", path, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil, fmt.Errorf("github %s: %w", path, ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		return nil, nil, &apiError{path: path, status: resp.StatusCode, msg: refusal(resp, body)}
	case int64(len(body)) > limit:
		return nil, nil, fmt.Errorf("github %s: answer over %d bytes", path, limit)
	}
	return body, resp.Header, nil
}

// refusal words a refused answer for the log: the rate limit says when it
// resets, anything else carries GitHub's message.
func refusal(resp *http.Response, body []byte) string {
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return "rate limit exhausted until " + time.Unix(reset, 0).UTC().Format(time.RFC3339) +
				" (set GITHUB_TOKEN for 5000 requests an hour)"
		}
		return "rate limit exhausted"
	}
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &m) == nil && m.Message != "" {
		return m.Message
	}
	return strings.TrimSpace(string(body[:min(len(body), 200)]))
}

// getJSON is get decoded into out.
func (c *Client) getJSON(ctx context.Context, path string, query url.Values, out any) (http.Header, error) {
	body, h, err := c.get(ctx, path, query, "", maxJSONBytes)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, fmt.Errorf("github %s: decode: %w", path, err)
	}
	return h, nil
}

// rawFile reads a file at ref (or the default branch, ref "") through
// raw.githubusercontent.com, up to maxFileBytes. truncated says the file
// is longer. A binary file is an error: nothing a model could read.
func (c *Client) rawFile(ctx context.Context, owner, name, ref, path string) (text string, truncated bool, err error) {
	if ref == "" {
		ref = "HEAD"
	}
	u := c.rawBase + "/" + escapePath(owner+"/"+name+"/"+ref+"/"+strings.Trim(path, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("github raw %s/%s/%s: %w", owner, name, path, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", false, fmt.Errorf("github raw %s/%s/%s: %w", owner, name, path, ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		return "", false, fmt.Errorf("github raw %s/%s/%s: %d", owner, name, path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("github raw %s/%s/%s: read: %w", owner, name, path, err)
	}
	if len(body) > maxFileBytes {
		body, truncated = body[:maxFileBytes], true
	}
	if isBinary(body) {
		return "", false, fmt.Errorf("github raw %s/%s/%s: a binary file", owner, name, path)
	}
	return strings.ToValidUTF8(string(body), "�"), truncated, nil
}

// isBinary sniffs a file the way git does: a NUL byte in its first 8 000
// bytes. Invalid UTF-8 in a text file (Latin-1, a cut at maxFileBytes) is
// replaced, not refused.
func isBinary(b []byte) bool {
	return bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0
}

// hasNextPage reports a Link header with rel="next": the list goes on.
func hasNextPage(h http.Header) bool {
	return strings.Contains(h.Get("Link"), `rel="next"`)
}
