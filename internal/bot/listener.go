// Package bot implements a Telegram long-polling listener that summarizes
// arbitrary URLs posted in the configured chat/channel, and answers presses of
// the research button under feed posts (see research.go).
//
// Design choices:
//   - Long polling (not webhooks) so we don't need to expose an inbound port.
//   - Only one in-flight summarization at a time (single worker, bounded queue)
//     so a spam burst can't run away with our LLM budget.
//   - Restricted to a single chat (TELEGRAM_CHAT_ID) — random groups can't
//     drain quota by adding the bot.
//   - On restart we ignore messages older than (start_time - 30s) to avoid
//     re-summarizing the backlog of updates the bot accumulated while down.
//     Button presses from that backlog are still handled: a press carries no
//     time of its own, and recording it is cheap and idempotent.
//   - The polling loop never does slow work: URLs and button presses go to
//     their own workers through bounded queues.
package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/summarizer"
)

const (
	pollTimeoutSec    = 30 // long-poll timeout (seconds)
	jobQueueCapacity  = 16
	jobProcessTimeout = 5 * time.Minute
	staleGrace        = 30 * time.Second
)

// allowedUpdateTypes scopes getUpdates to only what we need. callback_query
// is requested even with research off: a press of a button posted while it
// was on still deserves an answer instead of a spinner that times out.
var allowedUpdateTypes = []string{"message", "channel_post", "edited_message", "edited_channel_post", "callback_query"}

type Service struct {
	allowedChat int64
	fetcher     fetcher.ContentFetcher
	summarizer  summarizer.Summarizer
	telegram    *telegram.Client
	http        *http.Client
	logger      *slog.Logger
	started     time.Time
	jobs        chan urlJob
	research    ResearchConfig
	callbacks   chan *CallbackQuery
	stories     StoryStore
}

// Option adjusts a Service built by New.
type Option func(*Service)

// StoryStore records the summaries of links posted in the chat;
// *postgres.Store implements it.
type StoryStore interface {
	// SaveOnDemand stores the summary, overwriting an earlier one of the
	// same link; a zero TelegramMsgID keeps the stored post id.
	SaveOnDemand(ctx context.Context, summary domain.Summary) error
}

// WithStories stores every on-demand summary. Without a store the reply's
// links lead nowhere: «Подробнее →» opens the story's page on the site and
// the research button researches the stored story, so an unstored reply goes
// out with neither.
func WithStories(st StoryStore) Option {
	return func(s *Service) { s.stories = st }
}

type urlJob struct {
	msgID      int64
	url        string
	receivedAt time.Time
}

// New constructs the listener. Returns an error if TELEGRAM_CHAT_ID isn't a
// numeric ID (we need numeric to match against incoming Chat.ID).
func New(tg *telegram.Client, f fetcher.ContentFetcher, s summarizer.Summarizer, logger *slog.Logger, opts ...Option) (*Service, error) {
	id, err := strconv.ParseInt(tg.ChatID(), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("bot listener requires numeric TELEGRAM_CHAT_ID, got %q: %w", tg.ChatID(), err)
	}
	svc := &Service{
		allowedChat: id,
		fetcher:     f,
		summarizer:  s,
		telegram:    tg,
		http:        &http.Client{Timeout: time.Duration(pollTimeoutSec+5) * time.Second},
		logger:      logger,
		jobs:        make(chan urlJob, jobQueueCapacity),
		started:     time.Now(),
		callbacks:   make(chan *CallbackQuery, callbackQueueCapacity),
	}
	for _, opt := range opts {
		opt(svc)
	}
	return svc, nil
}

// Run starts polling, the URL worker and the button-press workers. Blocks
// until ctx is done.
func (s *Service) Run(ctx context.Context) error {
	s.logger.Info("starting telegram bot listener", "chat", s.allowedChat, "research", s.research.Service != nil)
	go s.worker(ctx)
	for range callbackWorkers {
		go s.callbackWorker(ctx)
	}
	return s.poll(ctx)
}

// --- polling loop ---

func (s *Service) poll(ctx context.Context) error {
	var offset int64
	for ctx.Err() == nil {
		ups, err := s.getUpdates(ctx, offset, pollTimeoutSec)
		if err != nil {
			s.logger.Warn("getUpdates failed", "err", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
			continue
		}
		for _, u := range ups {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			s.handleUpdate(ctx, u)
		}
	}
	return ctx.Err()
}

type getUpdatesResponse struct {
	OK          bool     `json:"ok"`
	Description string   `json:"description"`
	Result      []Update `json:"result"`
}

func (s *Service) getUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	body, _ := json.Marshal(map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": allowedUpdateTypes,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/bot%s/getUpdates", s.telegram.APIBase(), s.telegram.Token()),
		strings.NewReader(string(body)))
	if err != nil {
		return nil, redactURL(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		// Logged by poll every 5 s while Telegram is unreachable: without the
		// redaction each line would carry the bot token.
		return nil, redactURL(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var r getUpdatesResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decode getUpdates: %w (raw=%s)", err, truncate(string(raw), 200))
	}
	if !r.OK {
		return nil, fmt.Errorf("getUpdates: %s", r.Description)
	}
	return r.Result, nil
}

// --- update handling ---

func (s *Service) handleUpdate(_ context.Context, u Update) {
	if u.CallbackQuery != nil {
		s.dispatchCallback(u.CallbackQuery)
		return
	}
	msg := u.firstMessage()
	if msg == nil {
		return
	}
	if msg.Chat.ID != s.allowedChat {
		s.logger.Debug("ignoring message from non-allowed chat", "chat", msg.Chat.ID)
		return
	}
	if msg.From != nil && msg.From.IsBot {
		return
	}
	// Ignore backlog from before we started (with a small grace window for clock skew).
	msgTime := time.Unix(msg.Date, 0)
	if msgTime.Before(s.started.Add(-staleGrace)) {
		s.logger.Debug("skipping stale message", "msg_id", msg.MessageID, "age", time.Since(msgTime))
		return
	}

	urls := extractURLs(msg)
	if len(urls) == 0 {
		return
	}
	var target string
	for _, candidate := range urls {
		if isInterestingURL(candidate) {
			target = candidate
			break
		}
	}
	if target == "" {
		return
	}

	job := urlJob{msgID: msg.MessageID, url: target, receivedAt: time.Now()}
	select {
	case s.jobs <- job:
		s.logger.Info("queued URL for on-demand summary", "url", target, "from_msg", msg.MessageID)
	default:
		s.logger.Warn("job queue full, dropping URL", "url", target)
	}
}

// --- worker ---

func (s *Service) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.jobs:
			s.process(ctx, job)
		}
	}
}

func (s *Service) process(ctx context.Context, job urlJob) {
	s.logger.Info("on-demand summarize", "url", job.url, "wait", time.Since(job.receivedAt))
	cctx, cancel := context.WithTimeout(ctx, jobProcessTimeout)
	defer cancel()

	story := domain.Story{
		SourceName: domain.SourceOnDemand,
		ExternalID: ondemandID(job.url),
		URL:        job.url,
		Title:      titleFromURL(job.url),
		PostedAt:   time.Now(),
	}

	content, err := s.fetcher.Fetch(cctx, story)
	if err != nil {
		s.logger.Warn("on-demand fetch failed", "url", job.url, "err", err)
		_ = s.telegram.SendText(cctx, job.msgID, "⚠ Не удалось получить содержимое страницы: "+err.Error())
		return
	}
	// The host is only the fallback headline: the bold line of the reply and
	// the H1 of the story's page.
	if t := strings.TrimSpace(content.Title); t != "" {
		story.Title = t
	}

	summary, err := s.summarizer.Summarize(cctx, story, content)
	if err != nil {
		s.logger.Warn("on-demand summarize failed", "url", job.url, "err", err)
		_ = s.telegram.SendText(cctx, job.msgID, "⚠ Не удалось сделать саммари: "+err.Error())
		return
	}

	// Stored before the reply goes out, so its links work from the first
	// second: «Подробнее →» opens the story's page, and a press of the
	// research button finds the story. An unstored reply carries neither (an
	// empty StoryID drops the page link and the button).
	stored := s.save(cctx, summary)
	reply := summary
	if !stored {
		reply.StoryID = ""
	}
	msgID, err := s.telegram.PublishReply(cctx, job.msgID, reply, stored)
	if err != nil {
		s.logger.Warn("on-demand publish failed", "url", job.url, "err", err)
		return
	}
	// The reply's id goes with the story: the deep dive is announced under
	// it, and the podcast under the announcement.
	if stored && msgID != 0 {
		summary.TelegramMsgID = msgID
		if !s.save(cctx, summary) {
			s.logger.Warn("on-demand reply id not stored; the story's deep dive will stay on the site", "url", job.url, "msg_id", msgID)
		}
	}
	s.logger.Info("on-demand summary published", "url", job.url, "story", summary.StoryID, "title", summary.Title,
		"repo", content.Repo, "stored", stored, "msg_id", msgID, "took", time.Since(job.receivedAt))
}

// save stores an on-demand summary and reports whether it is stored.
func (s *Service) save(ctx context.Context, summary domain.Summary) bool {
	if s.stories == nil {
		return false
	}
	if err := s.stories.SaveOnDemand(ctx, summary); err != nil {
		s.logger.Warn("on-demand summary not stored", "story", summary.StoryID, "err", err)
		return false
	}
	return true
}

// --- helpers ---

var urlRE = regexp.MustCompile(`https?://[^\s<>"',()]+`)

// extractURLs reads message text+entities and returns unique URLs in document order.
// Telegram entity offsets are UTF-16 code units, not bytes, so we decode through utf16.
func extractURLs(m *Message) []string {
	text, entities := textAndEntities(m)
	seen := map[string]bool{}
	var out []string

	if len(entities) > 0 {
		u16 := utf16.Encode([]rune(text))
		for _, e := range entities {
			switch e.Type {
			case "url":
				end := e.Offset + e.Length
				if e.Offset < 0 || end > len(u16) {
					continue
				}
				u := string(utf16.Decode(u16[e.Offset:end]))
				if u != "" && !seen[u] {
					seen[u] = true
					out = append(out, u)
				}
			case "text_link":
				if e.URL != "" && !seen[e.URL] {
					seen[e.URL] = true
					out = append(out, e.URL)
				}
			}
		}
	}
	// Fallback regex in case the client/forward didn't populate entities.
	for _, u := range urlRE.FindAllString(text, -1) {
		u = strings.TrimRight(u, ".,;:)]}>")
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

func textAndEntities(m *Message) (string, []Entity) {
	if m.Caption != "" {
		return m.Caption, m.CaptionEntities
	}
	return m.Text, m.Entities
}

// isInterestingURL filters out hosts we don't want to summarize (Telegram itself,
// localhost, IP literals etc).
func isInterestingURL(raw string) bool {
	p, err := url.Parse(raw)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return false
	}
	host := strings.ToLower(p.Hostname())
	switch host {
	case "t.me", "telegram.me", "telegram.org", "telegra.ph", "localhost":
		return false
	}
	return true
}

func titleFromURL(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return u
	}
	return p.Host
}

func ondemandID(u string) string {
	h := sha256.Sum256([]byte(u))
	return "ondemand-" + hex.EncodeToString(h[:8])
}

// redactURL strips the request URL — and the bot token in it — from a
// transport error: *url.Error prints the full URL before the cause.
func redactURL(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("%s: %w", uerr.Op, uerr.Err)
	}
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
