package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"
)

// The research button: every new feed post carries one, anyone in the channel
// may press it, and the bot turns the press into a deep-dive request. Once the
// deep dive is published the same button becomes a link to it, so the post
// itself leads to the result.
const (
	// ResearchButtonText labels the button while the deep dive can be ordered.
	ResearchButtonText = "🔎 Разбор и подкаст"
	// ResearchLinkText labels the URL button that replaces it once the deep
	// dive is published (the worker sets it; the bot re-applies it).
	ResearchLinkText = "📖 Разбор"

	researchCallbackPrefix = "rs:"
	// maxCallbackData is the Bot API limit on callback_data, in bytes. A
	// longer value fails the whole sendMessage, so the post would be lost for
	// the sake of its button.
	maxCallbackData = 64
	// maxCallbackAnswer is the Bot API limit on an answerCallbackQuery text.
	maxCallbackAnswer = 200
)

// WithResearchButton attaches the research button to posts made by Publish.
// Off by default: a button that nobody handles leaves a spinner and no answer.
func WithResearchButton(on bool) Option {
	return func(c *Client) { c.researchButton = on }
}

// ResearchCallbackData encodes a story as the button's callback_data,
// "rs:<source>:<id>". ok is false when the story cannot be encoded: a missing
// part, a colon in the source (the id may contain colons: it is the rest of
// the string), or more than 64 bytes.
func ResearchCallbackData(source, externalID string) (data string, ok bool) {
	if source == "" || externalID == "" || strings.Contains(source, ":") {
		return "", false
	}
	data = researchCallbackPrefix + source + ":" + externalID
	if len(data) > maxCallbackData {
		return "", false
	}
	return data, true
}

// ParseResearchCallback reverses ResearchCallbackData. ok is false for any
// other callback_data, including a well-formed prefix with an empty part.
func ParseResearchCallback(data string) (source, externalID string, ok bool) {
	rest, found := strings.CutPrefix(data, researchCallbackPrefix)
	if !found {
		return "", "", false
	}
	source, externalID, found = strings.Cut(rest, ":")
	if !found || source == "" || externalID == "" {
		return "", "", false
	}
	return source, externalID, true
}

type inlineKeyboardMarkup struct {
	InlineKeyboard [][]inlineKeyboardButton `json:"inline_keyboard"`
}

// inlineKeyboardButton is either a callback button or a URL button: the Bot
// API requires exactly one of the two.
type inlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// researchKeyboard is the reply_markup of a feed post, or nil when the story
// cannot be encoded as callback_data — the post then goes out without the
// button rather than failing.
func researchKeyboard(source, externalID string) *inlineKeyboardMarkup {
	data, ok := ResearchCallbackData(source, externalID)
	if !ok {
		return nil
	}
	return &inlineKeyboardMarkup{InlineKeyboard: [][]inlineKeyboardButton{{
		{Text: ResearchButtonText, CallbackData: data},
	}}}
}

type answerCallbackRequest struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
	ShowAlert       bool   `json:"show_alert,omitempty"`
}

// AnswerCallback answers a button press: text is shown as a toast (or, with
// alert, a dialog the user has to dismiss); "" only stops the spinner.
// Telegram accepts the answer for about 15 seconds after the press; a later
// one fails with "query is too old", which the caller should only log. A text
// over the 200-character limit is clipped rather than refused.
func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string, alert bool) error {
	if callbackID == "" {
		return errors.New("telegram answerCallbackQuery: empty callback id")
	}
	return c.callAPI(ctx, "answerCallbackQuery", answerCallbackRequest{
		CallbackQueryID: callbackID,
		Text:            clipUTF16(text, maxCallbackAnswer),
		ShowAlert:       alert,
	}, nil)
}

// AnnounceReply posts html (parse_mode HTML) as a reply to replyTo in the
// default chat and returns the new message id: the deep dive's announcement,
// which its podcast then replies to. allow_sending_without_reply keeps the
// announcement when the story post was deleted by hand. replyTo must be set:
// a story without a known channel post gets no channel post at all, and a
// caller bug must not turn into a stray top-level post.
func (c *Client) AnnounceReply(ctx context.Context, replyTo int64, html string) (int64, error) {
	if replyTo == 0 {
		return 0, errors.New("telegram: AnnounceReply needs a message to reply to")
	}
	return c.sendReturningID(ctx, sendMessageRequest{
		ChatID:                c.chatID,
		Text:                  html,
		ParseMode:             "HTML",
		DisableWebPagePreview: false,
		ReplyParameters:       &replyParameters{MessageID: replyTo, AllowSendingWithoutReply: true},
	})
}

type editReplyMarkupRequest struct {
	ChatID      string               `json:"chat_id"`
	MessageID   int64                `json:"message_id"`
	ReplyMarkup inlineKeyboardMarkup `json:"reply_markup"`
}

// SetPostButtonURL replaces a post's inline keyboard with a single URL button
// (editMessageReplyMarkup): once the deep dive is out, the research button
// becomes the link to it. Setting the button the post already has is a
// success — Telegram refuses it as "message is not modified", and the bot
// re-applies the link on every press of an already-done research.
func (c *Client) SetPostButtonURL(ctx context.Context, messageID int64, text, url string) error {
	if messageID == 0 || text == "" || url == "" {
		return fmt.Errorf("telegram editMessageReplyMarkup: message %d, text %q, url %q: all are required", messageID, text, url)
	}
	// A feed report has a button per story: its keyboard is rebuilt from
	// the store, which knows which of its stories have their deep dive.
	if handled, err := c.refreshReportKeyboard(ctx, messageID); handled {
		return err
	}
	return c.editReplyMarkup(ctx, messageID, inlineKeyboardMarkup{InlineKeyboard: [][]inlineKeyboardButton{{
		{Text: text, URL: url},
	}}})
}

// editReplyMarkup replaces a post's keyboard; "message is not modified"
// (the post already has it) is a success.
func (c *Client) editReplyMarkup(ctx context.Context, messageID int64, kb inlineKeyboardMarkup) error {
	err := c.callAPI(ctx, "editMessageReplyMarkup", editReplyMarkupRequest{
		ChatID:      c.chatID,
		MessageID:   messageID,
		ReplyMarkup: kb,
	}, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && strings.Contains(apiErr.Description, "message is not modified") {
		return nil
	}
	return err
}

// clipUTF16 shortens s to at most max UTF-16 code units, the unit the Bot API
// counts in, without splitting a surrogate pair.
func clipUTF16(s string, max int) string {
	if len(utf16.Encode([]rune(s))) <= max {
		return s
	}
	var (
		b strings.Builder
		n int
	)
	for _, r := range s {
		w := utf16.RuneLen(r)
		if w < 0 {
			w = 1 // invalid rune: Encode writes U+FFFD, one unit
		}
		if n+w > max-1 { // leave room for the ellipsis
			break
		}
		b.WriteRune(r)
		n += w
	}
	return b.String() + "…"
}
