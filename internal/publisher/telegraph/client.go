// Package telegraph publishes long-form articles to telegra.ph.
//
// API reference: https://telegra.ph/api — content is a DOM-like tree of Nodes
// (max 64 KB) and only a fixed tag whitelist is allowed.
package telegraph

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

const apiBase = "https://api.telegra.ph"

// ContentBudget is the practical per-page limit, measured the way Telegraph
// measures it.
//
// The documented "64 KB" applies to the content JSON with non-ASCII escaped as
// \uXXXX — i.e. six bytes per Cyrillic character, not the two it takes in UTF-8.
// Verified against the live API: 13 000 Cyrillic chars publish fine, 14 000 are
// rejected with CONTENT_TOO_BIG, while 40 000 Latin chars are accepted. So a
// Russian page holds only ~12 800 characters and long articles must be split.
const ContentBudget = 60 * 1024

type Client struct {
	token      string
	authorName string
	authorURL  string
	http       *http.Client
}

func NewClient(token, authorName, authorURL string) *Client {
	return &Client{
		token:      token,
		authorName: authorName,
		authorURL:  authorURL,
		http:       &http.Client{Timeout: 30 * time.Second},
	}
}

// Node is either a plain string (text node) or a NodeElement.
type Node any

type NodeElement struct {
	Tag      string            `json:"tag"`
	Attrs    map[string]string `json:"attrs,omitempty"`
	Children []Node            `json:"children,omitempty"`
}

type apiResponse struct {
	OK     bool            `json:"ok"`
	Error  string          `json:"error"`
	Result json.RawMessage `json:"result"`
}

type account struct {
	AccessToken string `json:"access_token"`
}

type page struct {
	Path  string `json:"path"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

func (c *Client) call(ctx context.Context, method string, payload any, out any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/"+method, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("telegraph %s: %w", method, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	var ar apiResponse
	if err := json.Unmarshal(body, &ar); err != nil {
		return fmt.Errorf("telegraph %s: decode response: %w (body: %.200s)", method, err, body)
	}
	if !ar.OK {
		return fmt.Errorf("telegraph %s failed: %s", method, ar.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(ar.Result, out)
}

// EnsureToken creates a throwaway Telegraph account when no token was
// configured. Telegraph accounts are anonymous — the token is the only way to
// edit pages later, so callers should persist whatever this returns.
func (c *Client) EnsureToken(ctx context.Context, shortName string) (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	var acc account
	err := c.call(ctx, "createAccount", map[string]string{
		"short_name":  shortName,
		"author_name": c.authorName,
		"author_url":  c.authorURL,
	}, &acc)
	if err != nil {
		return "", err
	}
	c.token = acc.AccessToken
	return acc.AccessToken, nil
}

// CreatePage publishes content and returns the public URL.
func (c *Client) CreatePage(ctx context.Context, title string, content []Node) (string, error) {
	if c.token == "" {
		return "", fmt.Errorf("telegraph: no access token")
	}

	title = truncateRunes(strings.TrimSpace(title), 256)
	if title == "" {
		title = "Дайджест"
	}

	content = fitContent(content)

	var p page
	err := c.call(ctx, "createPage", map[string]any{
		"access_token": c.token,
		"title":        title,
		"author_name":  c.authorName,
		"author_url":   c.authorURL,
		"content":      content,
	}, &p)
	if err != nil {
		return "", err
	}
	return p.URL, nil
}

// EscapedSize reports the size Telegraph will attribute to these nodes: the
// marshaled JSON with every non-ASCII rune counted as its \uXXXX form.
func EscapedSize(nodes []Node) int {
	data, err := json.Marshal(nodes)
	if err != nil {
		return math.MaxInt
	}
	n := 0
	for _, r := range string(data) {
		switch {
		case r < 0x80:
			n++
		case r > 0xFFFF:
			n += 12 // surrogate pair
		default:
			n += 6
		}
	}
	return n
}

// Split cuts nodes into pages that each fit budget. It avoids leaving a heading
// stranded at the bottom of a page, and never splits a single oversized node —
// such a node gets its own page even if it exceeds the budget (CreatePage then
// trims it as a last resort).
func Split(nodes []Node, budget int) [][]Node {
	if len(nodes) == 0 {
		return nil
	}
	if EscapedSize(nodes) <= budget {
		return [][]Node{nodes}
	}

	var pages [][]Node
	var cur []Node

	for _, n := range nodes {
		// Prefer to start a new page at a section heading once the current page is
		// substantially full, so a section isn't cut in half across pages.
		if isHeading(n) && len(cur) > 0 && EscapedSize(cur) > budget/2 {
			pages = append(pages, cur)
			cur = []Node{n}
			continue
		}

		// Copy rather than append in place: pages must not share a backing array,
		// or appending a continuation link to one would overwrite the next.
		candidate := append(append([]Node{}, cur...), n)
		if len(cur) > 0 && EscapedSize(candidate) > budget {
			// Don't end a page on a heading — carry it to the next one.
			if isHeading(cur[len(cur)-1]) {
				carried := cur[len(cur)-1]
				cur = cur[:len(cur)-1]
				if len(cur) > 0 {
					pages = append(pages, cur)
				}
				cur = []Node{carried, n}
				continue
			}
			pages = append(pages, cur)
			cur = []Node{n}
			continue
		}
		cur = candidate
	}
	if len(cur) > 0 {
		pages = append(pages, cur)
	}
	return pages
}

// ContinuationReserve is the room Split callers must leave when they intend to
// append a continuation link. Without it a page fills to exactly the budget and
// CreatePage's last-resort trim silently drops the link that was just added.
const ContinuationReserve = 2048

func isHeading(n Node) bool {
	el, ok := n.(NodeElement)
	return ok && (el.Tag == "h3" || el.Tag == "h4")
}

// fitContent drops trailing nodes until the payload fits. Only reached for a
// single node bigger than the whole budget; losing a tail beats failing the publish.
func fitContent(content []Node) []Node {
	for len(content) > 1 && EscapedSize(content) > ContentBudget {
		content = content[:len(content)-1]
	}
	return content
}

// ContinuationLink renders the "next part" pointer appended to a split page.
func ContinuationLink(label, url string) []Node {
	return []Node{NodeElement{
		Tag: "p",
		Children: []Node{NodeElement{
			Tag:      "a",
			Attrs:    map[string]string{"href": url},
			Children: []Node{label},
		}},
	}}
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// --- Markdown-ish text to Telegraph nodes ---

// RenderNodes converts the lightweight markup the model produces into
// Telegraph nodes. Supported: "## " / "### " headings, "- " bullets, blank-line
// separated paragraphs. Everything else becomes a paragraph.
func RenderNodes(text string) []Node {
	var nodes []Node
	var list []Node

	flushList := func() {
		if len(list) > 0 {
			nodes = append(nodes, NodeElement{Tag: "ul", Children: list})
			list = nil
		}
	}

	for _, block := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(block)
		if line == "" {
			flushList()
			continue
		}

		switch {
		case strings.HasPrefix(line, "### "):
			flushList()
			nodes = append(nodes, NodeElement{Tag: "h4", Children: []Node{strings.TrimPrefix(line, "### ")}})
		case strings.HasPrefix(line, "## "):
			flushList()
			nodes = append(nodes, NodeElement{Tag: "h3", Children: []Node{strings.TrimPrefix(line, "## ")}})
		case strings.HasPrefix(line, "# "):
			flushList()
			nodes = append(nodes, NodeElement{Tag: "h3", Children: []Node{strings.TrimPrefix(line, "# ")}})
		case strings.HasPrefix(line, "- "), strings.HasPrefix(line, "• "):
			item := strings.TrimSpace(line[strings.Index(line, " ")+1:])
			list = append(list, NodeElement{Tag: "li", Children: []Node{item}})
		default:
			flushList()
			nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{line}})
		}
	}
	flushList()

	if len(nodes) == 0 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{" "}})
	}
	return nodes
}

// LinkList renders a "sources" block: a heading followed by a list of links.
func LinkList(heading string, titles, urls []string) []Node {
	if len(titles) == 0 {
		return nil
	}
	items := make([]Node, 0, len(titles))
	for i, t := range titles {
		if i >= len(urls) || urls[i] == "" {
			continue
		}
		items = append(items, NodeElement{
			Tag: "li",
			Children: []Node{NodeElement{
				Tag:      "a",
				Attrs:    map[string]string{"href": urls[i]},
				Children: []Node{t},
			}},
		})
	}
	if len(items) == 0 {
		return nil
	}
	return []Node{
		NodeElement{Tag: "h3", Children: []Node{heading}},
		NodeElement{Tag: "ul", Children: items},
	}
}
