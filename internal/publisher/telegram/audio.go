package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// Bot API limits for sendAudio (https://core.telegram.org/bots/api#sendaudio).
const (
	// maxAudioBytes is the upload cap for bots on the public Bot API. Checking
	// it here turns a slow 413 after a long upload into an instant error.
	maxAudioBytes = 50 << 20
	// maxCaptionLen is counted after entity parsing, i.e. on the visible text,
	// not on the HTML markup we send.
	maxCaptionLen = 1024

	// uploadTimeout bounds one sendAudio request end to end. A 15-minute
	// episode is ~7 MB; on a slow uplink that is minutes, not the 10 s the
	// text client allows.
	uploadTimeout = 5 * time.Minute
	// uploadAttempts covers flood-wait (429) and transient network failures.
	uploadAttempts = 3
	// maxRetryAfter is the longest flood-wait honoured in place. A longer one
	// is returned as an error: the podcast worker's own backoff is the better
	// place to wait than a goroutine holding a 10 MB body.
	maxRetryAfter = 5 * time.Minute
)

// Audio is one MP3 posted to the channel.
type Audio struct {
	FileName    string // e.g. "hn-digest-2026-09-29-2.mp3"; Telegram shows it on download
	Data        []byte // mp3 bytes (≤ 50 MB Bot API upload limit — checked before sending)
	Title       string // audio title shown by Telegram (episode title)
	Performer   string // show name
	DurationSec int    // 0 = let Telegram guess
	Caption     string // already-escaped HTML, ≤ 1024 visible characters
	Thumbnail   []byte // JPEG ≤ 200 kB, ≤ 320×320; optional
	ReplyTo     int64  // announcement message id; 0 = standalone post
}

type replyParameters struct {
	MessageID int64 `json:"message_id"`
	// AllowSendingWithoutReply keeps the episode postable when the
	// announcement was deleted by hand — a lost reply thread is better than a
	// lost episode.
	AllowSendingWithoutReply bool `json:"allow_sending_without_reply"`
}

// SendAudio uploads the episode to the default chat via multipart/form-data
// sendAudio and returns the new message id. The caption is sent with parse_mode HTML;
// when ReplyTo != 0 the post replies to that message (reply_parameters, so a
// missing target does not fail the upload).
//
// The post is always silent (disable_notification). The digest announcement
// and its pin alerted subscribers minutes earlier. The worker starts when the
// digest is published, and the 2026-09-29-2 episode took 202 s to write,
// render and encode. Another alert for the same issue is noise. A standalone
// post (ReplyTo == 0) is silent as well. There the announcement id was lost or
// the announcement failed, but a silent post still appears in the channel and
// its unread count. It only skips the phone alert.
//
// 429 responses are retried after retry_after and network errors after a
// short backoff; each attempt re-sends the complete body. A network error can
// also mean Telegram got the file but the reply was lost, so a retry may
// duplicate the post — accepted, since a missing episode is the worse outcome.
// Other API errors (400, 403, 413…) are returned at once: retrying the same
// request cannot fix them.
func (c *Client) SendAudio(ctx context.Context, a Audio) (messageID int64, err error) {
	if err := a.validate(); err != nil {
		return 0, err
	}
	body, contentType, err := a.encode(c.chatID)
	if err != nil {
		return 0, fmt.Errorf("telegram sendAudio: build request: %w", err)
	}

	endpoint := c.methodURL("sendAudio")
	var lastErr error
	for attempt := 1; attempt <= uploadAttempts; attempt++ {
		if attempt > 1 {
			if err := sleepCtx(ctx, c.retryWait(lastErr, attempt)); err != nil {
				return 0, fmt.Errorf("telegram sendAudio: %w (last error: %w)", err, lastErr)
			}
		}

		// A fresh reader per attempt: the previous one was drained by the
		// failed request.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, fmt.Errorf("telegram sendAudio: %w", redact(err))
		}
		req.Header.Set("Content-Type", contentType)

		id, err := c.doUpload(req)
		if err == nil {
			return id, nil
		}
		if ctx.Err() != nil {
			return 0, fmt.Errorf("telegram sendAudio: %w", ctx.Err())
		}
		var fw *floodWait
		var ne *netError
		switch {
		case errors.As(err, &fw):
			if fw.wait > maxRetryAfter {
				return 0, fmt.Errorf("telegram sendAudio: %w", err)
			}
		case errors.As(err, &ne):
		default:
			return 0, fmt.Errorf("telegram sendAudio: %w", err)
		}
		lastErr = err
	}
	return 0, fmt.Errorf("telegram sendAudio: giving up after %d attempts: %w", uploadAttempts, lastErr)
}

// floodWait is a 429 with the pause Telegram asked for.
type floodWait struct {
	wait time.Duration
	desc string
}

func (e *floodWait) Error() string {
	return fmt.Sprintf("rate limited, retry after %s: %s", e.wait, e.desc)
}

// netError is a failure below the API (connection, timeout, truncated reply).
type netError struct{ err error }

func (e *netError) Error() string { return e.err.Error() }
func (e *netError) Unwrap() error { return e.err }

// doUpload performs one attempt and classifies its failure.
func (c *Client) doUpload(req *http.Request) (int64, error) {
	resp, err := c.upload.Do(req)
	if err != nil {
		return 0, &netError{redact(err)}
	}
	defer resp.Body.Close()

	// The reply is a small JSON object; the limit only guards against a proxy
	// answering with something huge.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, &netError{fmt.Errorf("read response: %w", err)}
	}

	var tg telegramResponse
	_ = json.Unmarshal(raw, &tg)
	if tg.OK {
		// Telegram always returns the Message; a missing id is reported as 0
		// rather than as an error, because the audio is already posted.
		if tg.Result == nil {
			return 0, nil
		}
		return tg.Result.MessageID, nil
	}

	desc := tg.Description
	if desc == "" {
		// Not a Bot API reply (e.g. a proxy's 413 page): show a bit of it.
		desc = snippet(raw, 200)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		wait := time.Second
		if tg.Parameters != nil && tg.Parameters.RetryAfter > 0 {
			wait = time.Duration(tg.Parameters.RetryAfter) * time.Second
		}
		return 0, &floodWait{wait: wait, desc: desc}
	}
	return 0, fmt.Errorf("telegram error %d: %s", resp.StatusCode, desc)
}

// retryWait is the pause before attempt n (n ≥ 2) after lastErr.
func (c *Client) retryWait(lastErr error, attempt int) time.Duration {
	var fw *floodWait
	if errors.As(lastErr, &fw) {
		return fw.wait
	}
	return c.retryBackoff * time.Duration(attempt-1)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a Audio) validate() error {
	switch {
	case len(a.Data) == 0:
		return errors.New("telegram sendAudio: empty audio")
	case len(a.Data) > maxAudioBytes:
		return fmt.Errorf("telegram sendAudio: audio is %d bytes, Bot API limit is %d", len(a.Data), maxAudioBytes)
	}
	if n := captionLen(a.Caption); n > maxCaptionLen {
		return fmt.Errorf("telegram sendAudio: caption is %d characters after HTML parsing, limit is %d", n, maxCaptionLen)
	}
	return nil
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// captionLen approximates Telegram's count: markup removed, entities decoded,
// measured in UTF-16 code units (the unit of Bot API lengths; equal to runes
// for Cyrillic, stricter for emoji). Counting the raw HTML instead would
// reject a short caption that carries a long link.
func captionLen(caption string) int {
	text := html.UnescapeString(htmlTagRe.ReplaceAllString(caption, ""))
	return len(utf16.Encode([]rune(text)))
}

// encode builds the multipart body once; the caller replays it per attempt.
func (a Audio) encode(chatID string) (body []byte, contentType string, err error) {
	var buf bytes.Buffer
	buf.Grow(len(a.Data) + len(a.Thumbnail) + 4<<10)
	mw := multipart.NewWriter(&buf)

	// disable_notification is unconditional; SendAudio explains why.
	fields := [][2]string{{"chat_id", chatID}, {"disable_notification", "true"}}
	if a.Caption != "" {
		fields = append(fields, [2]string{"caption", a.Caption}, [2]string{"parse_mode", "HTML"})
	}
	if a.Title != "" {
		fields = append(fields, [2]string{"title", a.Title})
	}
	if a.Performer != "" {
		fields = append(fields, [2]string{"performer", a.Performer})
	}
	if a.DurationSec > 0 {
		fields = append(fields, [2]string{"duration", strconv.Itoa(a.DurationSec)})
	}
	if a.ReplyTo != 0 {
		rp, err := json.Marshal(replyParameters{MessageID: a.ReplyTo, AllowSendingWithoutReply: true})
		if err != nil {
			return nil, "", err
		}
		fields = append(fields, [2]string{"reply_parameters", string(rp)})
	}
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, "", err
		}
	}

	name := a.FileName
	if name == "" {
		name = "podcast.mp3"
	}
	if err := writeFile(mw, "audio", name, "audio/mpeg", a.Data); err != nil {
		return nil, "", err
	}
	// Telegram documents the thumbnail limits (JPEG, ≤ 200 kB, ≤ 320×320) as
	// "should" and ignores a thumbnail it cannot use, so they are not checked
	// here: a bad cover must not block the episode.
	if len(a.Thumbnail) > 0 {
		if err := writeFile(mw, "thumbnail", "cover.jpg", "image/jpeg", a.Thumbnail); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// writeFile adds a file part with an explicit Content-Type; CreateFormFile
// would label everything application/octet-stream.
func writeFile(mw *multipart.Writer, field, fileName, contentType string, data []byte) error {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`,
		quoteEscaper.Replace(field), quoteEscaper.Replace(fileName)))
	h.Set("Content-Type", contentType)
	w, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func snippet(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	if s == "" {
		return "empty response"
	}
	return s
}
