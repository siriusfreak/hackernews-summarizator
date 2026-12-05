package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/tglink"
)

// defaultAPIBase is the public Bot API. Tests and the end-to-end check point
// the client at an httptest server instead (WithAPIBase).
const defaultAPIBase = "https://api.telegram.org"

type Client struct {
	siteBaseURL string
	ivRHash     string
	token       string
	chatID      string
	apiBase     string
	http        *http.Client
	// upload is separate from http: a ~10 MB sendAudio outlives the 10 s budget
	// that is right for text messages.
	upload *http.Client
	// retryBackoff is the pause before re-sending an upload after a network
	// error (multiplied by the attempt number); tests shrink it.
	retryBackoff time.Duration
	// researchButton puts the research button under feed posts
	// (WithResearchButton).
	researchButton bool
	// reportItems tells report posts apart (WithReportItems).
	reportItems ReportItemsFunc
	// sourceLabels name the sources in the report (WithSourceLabels).
	sourceLabels map[string]string
}

// Option adjusts a Client built by NewClientWithOptions.
type Option func(*Client)

// WithAPIBase points the client at another Bot API origin (an httptest server,
// a self-hosted telegram-bot-api). A trailing slash is ignored.
func WithAPIBase(url string) Option {
	return func(c *Client) {
		if url = strings.TrimRight(url, "/"); url != "" {
			c.apiBase = url
		}
	}
}

// NewClient builds the bot client. siteBaseURL is the public origin of the web
// UI; posts link there for the full text.
func NewClient(token, chatID, siteBaseURL, ivRHash string) *Client {
	return NewClientWithOptions(token, chatID, siteBaseURL, ivRHash)
}

// NewClientWithOptions is NewClient with overrides; NewClient keeps its
// signature so existing callers are untouched.
func NewClientWithOptions(token, chatID, siteBaseURL, ivRHash string, opts ...Option) *Client {
	c := &Client{
		token:        token,
		chatID:       chatID,
		siteBaseURL:  siteBaseURL,
		ivRHash:      ivRHash,
		apiBase:      defaultAPIBase,
		http:         &http.Client{Timeout: 10 * time.Second},
		upload:       &http.Client{Timeout: uploadTimeout},
		retryBackoff: 3 * time.Second,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// methodURL builds a Bot API endpoint. The URL embeds the token, so it must
// never reach an error message or a log line — see redact.
func (c *Client) methodURL(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", c.apiBase, c.token, method)
}

// redact strips the request URL (and with it the bot token) from a transport
// error: *url.Error prints the full URL, token included, before the cause.
func redact(err error) error {
	var uerr *neturl.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return err
}

// ChatID returns the default chat ID this client posts to.
func (c *Client) ChatID() string { return c.chatID }

// Token returns the bot token (used by the long-polling listener).
func (c *Client) Token() string { return c.token }

// APIBase returns the Bot API origin the client talks to, so the listener
// polls the same server the client posts to (the public API, or a test's).
func (c *Client) APIBase() string { return c.apiBase }

type sendMessageRequest struct {
	ChatID                string `json:"chat_id"`
	Text                  string `json:"text"`
	ParseMode             string `json:"parse_mode"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
	ReplyToMessageID      int64  `json:"reply_to_message_id,omitempty"`
	AllowSendWithoutReply bool   `json:"allow_sending_without_reply,omitempty"`
	// ReplyParameters is the current form of a reply; the two legacy fields
	// above stay for the posts that already use them.
	ReplyParameters *replyParameters      `json:"reply_parameters,omitempty"`
	ReplyMarkup     *inlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

type telegramResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	Result      *struct {
		MessageID int64 `json:"message_id"`
	} `json:"result"`
	Parameters *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// Publish sends a summary to the default chat (the scheduled feed) and
// returns the post's message id: the story's deep dive is later announced as
// a reply to it, and its research button is turned into a link to the result.
// With WithResearchButton the post carries that button (see researchKeyboard).
func (c *Client) Publish(ctx context.Context, summary domain.Summary) (int64, error) {
	msg := sendMessageRequest{
		ChatID:                c.chatID,
		Text:                  formatMessage(summary, c.siteBaseURL, c.ivRHash),
		ParseMode:             "HTML",
		DisableWebPagePreview: false,
	}
	if c.researchButton {
		msg.ReplyMarkup = researchKeyboard(summary.SourceName, summary.StoryID)
	}
	return c.sendReturningID(ctx, msg)
}

// PublishReply posts a summary as a reply to a specific message in the default
// chat and returns the reply's message id: the on-demand bot listener's answer
// to a link posted in the chat. research asks for the research button, which
// the reply gets under the same rule as a feed post (WithResearchButton); the
// caller asks only for a story it has stored, as a press of the button
// researches the stored story.
func (c *Client) PublishReply(ctx context.Context, replyToMessageID int64, summary domain.Summary, research bool) (int64, error) {
	msg := sendMessageRequest{
		ChatID:                c.chatID,
		Text:                  formatMessage(summary, c.siteBaseURL, c.ivRHash),
		ParseMode:             "HTML",
		DisableWebPagePreview: false,
		ReplyToMessageID:      replyToMessageID,
		AllowSendWithoutReply: true,
	}
	if research && c.researchButton {
		msg.ReplyMarkup = researchKeyboard(summary.SourceName, summary.StoryID)
	}
	return c.sendReturningID(ctx, msg)
}

// SendText posts a plain HTML-escaped string as a reply (or top-level if
// replyToMessageID == 0). Used for ack messages and error notifications.
func (c *Client) SendText(ctx context.Context, replyToMessageID int64, text string) error {
	return c.send(ctx, sendMessageRequest{
		ChatID:                c.chatID,
		Text:                  escapeHTML(text),
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
		ReplyToMessageID:      replyToMessageID,
		AllowSendWithoutReply: true,
	})
}

func (c *Client) send(ctx context.Context, msg sendMessageRequest) error {
	_, err := c.sendReturningID(ctx, msg)
	return err
}

func (c *Client) sendReturningID(ctx context.Context, msg sendMessageRequest) (int64, error) {
	var id int64
	err := c.callAPI(ctx, "sendMessage", msg, &id)
	return id, err
}

// callAPI POSTs to a Bot API method, retrying on 429. When msgID is non-nil it
// receives result.message_id from the response.
func (c *Client) callAPI(ctx context.Context, method string, payload any, msgID *int64) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	url := c.methodURL(method)

	for range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("telegram %s: %w", method, redact(err))
		}

		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var tgResp telegramResponse
		_ = json.Unmarshal(body, &tgResp)

		if tgResp.OK {
			if msgID != nil && tgResp.Result != nil {
				*msgID = tgResp.Result.MessageID
			}
			return nil
		}

		// Handle rate limit
		if resp.StatusCode == http.StatusTooManyRequests && tgResp.Parameters != nil {
			wait := time.Duration(tgResp.Parameters.RetryAfter) * time.Second
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
				continue
			}
		}

		return &APIError{Code: resp.StatusCode, Description: tgResp.Description}
	}

	return fmt.Errorf("telegram: max retries exceeded")
}

// APIError is a request the Bot API answered and refused. Callers match on
// Description for the few refusals that mean success (see SetPostButtonURL).
type APIError struct {
	Code        int
	Description string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram error %d: %s", e.Code, e.Description)
}

type pinRequest struct {
	ChatID              string `json:"chat_id"`
	MessageID           int64  `json:"message_id"`
	DisableNotification bool   `json:"disable_notification"`
}

// PublishDigest posts the digest announcement and returns its message id.
func (c *Client) PublishDigest(ctx context.Context, text string) (int64, error) {
	return c.sendReturningID(ctx, sendMessageRequest{
		ChatID:                c.chatID,
		Text:                  text,
		ParseMode:             "HTML",
		DisableWebPagePreview: false,
	})
}

// Pin pins a message in the default chat. Kept separate from PublishDigest so a
// missing "pin messages" admin right degrades to an unpinned post instead of
// marking the whole digest as failed — the article is already published by then.
func (c *Client) Pin(ctx context.Context, messageID int64) error {
	if messageID == 0 {
		return fmt.Errorf("telegram: no message id to pin")
	}
	return c.callAPI(ctx, "pinChatMessage", pinRequest{
		ChatID:              c.chatID,
		MessageID:           messageID,
		DisableNotification: false,
	}, nil)
}

// formatMessage renders the channel post: a teaser, not the whole summary. The
// full text lives on the site, so the post carries the headline idea, the tags
// and the links — anything longer buries the feed.
func formatMessage(s domain.Summary, siteBaseURL, ivRHash string) string {
	msg := ""
	if siteBaseURL != "" && s.SourceName != "" && s.StoryID != "" {
		page := fmt.Sprintf("%s/stories/%s/%s", strings.TrimRight(siteBaseURL, "/"), s.SourceName, s.StoryID)
		msg = tglink.PreviewAnchor(page, ivRHash)
	}
	if s.Title != "" {
		msg += fmt.Sprintf("<b>%s</b>\n\n", escapeHTML(s.Title))
	}
	msg += fmt.Sprintf("%s\n\n", escapeHTML(teaser(s.Text)))

	if len(s.Tags) > 0 {
		msg += strings.Join(s.Tags, " ") + "\n\n"
	}

	var links []string
	if siteBaseURL != "" && s.SourceName != "" && s.StoryID != "" {
		page := fmt.Sprintf("%s/stories/%s/%s", strings.TrimRight(siteBaseURL, "/"), s.SourceName, s.StoryID)
		// The visible link is the plain page URL; the Instant View wrapper is an
		// invisible anchor at the top of the message (see below).
		links = append(links, fmt.Sprintf(`<a href="%s">Подробнее →</a>`, page))
	}
	if s.ArticleURL != "" {
		links = append(links, fmt.Sprintf(`<a href="%s">Статья</a>`, s.ArticleURL))
	}
	if s.DiscussURL != "" {
		links = append(links, fmt.Sprintf(`<a href="%s">Обсуждение</a>`, s.DiscussURL))
	}
	return msg + strings.Join(links, " | ")
}

// teaser keeps the summary's opening claim (the "TL;DR" line the writing prompt
// asks for) and drops the bullets, links and everything after them.
func teaser(text string) string { return teaserN(text, 320) }

// teaserN is teaser clipped to maxRunes.
func teaserN(text string, maxRunes int) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		if i := strings.Index(strings.ToUpper(line), "TL;DR"); i == 0 {
			line = strings.TrimSpace(strings.TrimLeft(line[len("TL;DR"):], " :—-"))
		}
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxRunes {
			return strings.TrimSpace(string(r[:maxRunes])) + "…"
		}
		return line
	}
	return ""
}

func escapeHTML(s string) string {
	replacer := map[rune]string{
		'<': "&lt;",
		'>': "&gt;",
		'&': "&amp;",
	}
	var buf bytes.Buffer
	for _, r := range s {
		if rep, ok := replacer[r]; ok {
			buf.WriteString(rep)
		} else {
			buf.WriteRune(r)
		}
	}
	return buf.String()
}
