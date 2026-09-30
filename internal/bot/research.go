package bot

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
)

// Button presses are answered by a small pool rather than in the polling loop
// or one goroutine per press. Answering takes a DB write and an
// answerCallbackQuery round trip; a Telegram hiccup of a few seconds on one
// press must neither stall getUpdates (and with it every other press, whose
// toast Telegram drops ~15 s after the tap) nor let a burst of presses open
// an unbounded number of connections.
const (
	callbackWorkers       = 4
	callbackQueueCapacity = 64
)

// Vars, not constants, so a test can shrink them.
var (
	// callbackTimeout bounds one press end to end. Telegram shows the toast
	// only within ~15 s of the tap, so work past that is wasted.
	callbackTimeout = 10 * time.Second
	// requestTimeout bounds the research Request inside a press, leaving at
	// least 3 s of callbackTimeout for answerCallbackQuery. A hung database
	// (a partition, a pool with every connection busy, a wait on the
	// request lock) blocks Request until its context ends; on the press's
	// own context that spent the whole budget, and the fallback toast then
	// went out on an expired context and never arrived — the user saw the
	// spinner time out instead of «Не получилось принять заявку…».
	requestTimeout = 7 * time.Second
)

// The toasts. Telegram shows up to 200 characters; these fit on two lines of
// a phone screen.
const (
	toastCreated    = "Готовлю разбор и подкаст — обычно 10–15 минут. Ответ появится под этим постом."
	toastInProgress = "Разбор уже готовится — появится под постом."
	toastDone       = "Разбор готов — кнопка под постом ведёт на него."
	// A failed request is re-queued by a press made an hour after the
	// failure (the store's rule), so the toast says when to come back.
	toastFailed      = "Разбор не получился — попробуйте ещё раз через час."
	toastLimited     = "На сегодня лимит разборов исчерпан — попробуйте завтра."
	toastUnknown     = "Для этого поста разбор недоступен."
	toastDisabled    = "Разборы сейчас выключены."
	toastUnavailable = "Не получилось принять заявку — попробуйте чуть позже."
)

// Researcher records a request for a deep dive into one story. Request is
// fast — a DB write with the limits applied — and the research itself runs in
// the research worker, so the bot can answer the press right away.
type Researcher interface {
	Request(ctx context.Context, source, id, via string, requesterID int64) (domain.ResearchRequest, domain.ResearchOutcome, error)
}

// ResearchConfig wires the research button to the research service.
type ResearchConfig struct {
	// Service handles the presses; nil answers every press with "Разборы
	// сейчас выключены.", as does a switched-off service (ResearchDisabled).
	Service Researcher
	// SiteBaseURL is the site's public origin. The post's button is turned
	// into a link to SiteBaseURL/digests/<slug> when a press finds the
	// research done; "" skips that.
	SiteBaseURL string
	// UserDailyLimit is RESEARCH_USER_DAILY_LIMIT, quoted in the toast of a
	// user who reached it; 0 words the toast without the number.
	UserDailyLimit int
}

// WithResearch turns on the handling of research-button presses. Without it
// a press is still answered, with "Разборы сейчас выключены.".
func WithResearch(rc ResearchConfig) Option {
	return func(s *Service) { s.research = rc }
}

// dispatchCallback runs in the polling loop, so it only filters and queues.
// Presses from other chats are ignored without an answer: the bot posts its
// buttons in the configured chat only, so anything else is not ours to serve
// (a forwarded copy, a stranger's chat that added the bot).
func (s *Service) dispatchCallback(cq *CallbackQuery) {
	if cq.Message == nil || cq.Message.Chat.ID != s.allowedChat {
		s.logger.Debug("ignoring button press from non-allowed chat", "callback", cq.ID)
		return
	}
	if cq.From.IsBot {
		return
	}
	select {
	case s.callbacks <- cq:
	default:
		// The user can press again; a toast Telegram would drop anyway is
		// not worth blocking the loop for.
		s.logger.Warn("button queue full, dropping press", "callback", cq.ID, "data", cq.Data)
	}
}

func (s *Service) callbackWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case cq := <-s.callbacks:
			s.handleCallback(ctx, cq)
		}
	}
}

// handleCallback records the press and answers it with a toast. For a
// research that is already done it also re-applies the link button: the
// worker sets it when the deep dive is published, and if that edit failed the
// post still shows the old button — pressing it repairs the post.
func (s *Service) handleCallback(ctx context.Context, cq *CallbackQuery) {
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()

	source, id, ok := telegram.ParseResearchCallback(cq.Data)
	if !ok {
		// Not a button of ours: just stop the spinner.
		s.answer(ctx, cq, "")
		return
	}
	if s.research.Service == nil {
		s.answer(ctx, cq, toastDisabled)
		return
	}

	// The answer below still has the rest of ctx when Request times out.
	rctx, rcancel := context.WithTimeout(ctx, requestTimeout)
	req, outcome, err := s.research.Service.Request(rctx, source, id, domain.ResearchViaTelegram, cq.From.ID)
	rcancel()
	if err != nil {
		s.logger.Warn("research request failed", "source", source, "id", id, "user", cq.From.ID, "err", err)
		s.answer(ctx, cq, toastUnavailable)
		return
	}
	s.logger.Info("research button pressed", "source", source, "id", id, "user", cq.From.ID,
		"outcome", outcome.String(), "status", req.Status)
	s.answer(ctx, cq, toastFor(req, outcome, s.research.UserDailyLimit))

	if outcome == domain.ResearchExisting && req.Status == domain.ResearchDone {
		s.relinkPost(ctx, cq.Message.MessageID, source, id, req.DigestSlug)
	}
}

// answer sends the toast. A failure is only logged: the most common one is
// "query is too old" for a press from the backlog of a restart, and the
// request is recorded either way.
func (s *Service) answer(ctx context.Context, cq *CallbackQuery, text string) {
	if err := s.telegram.AnswerCallback(ctx, cq.ID, text, false); err != nil {
		s.logger.Info("could not answer button press", "callback", cq.ID, "err", err)
	}
}

// relinkPost points the post's button at the deep dive. The store returns
// the slug with every done request; without one (the digest was deleted) or
// without a site origin there is nothing to link, and the button stays.
func (s *Service) relinkPost(ctx context.Context, messageID int64, source, id, slug string) {
	base := strings.TrimRight(s.research.SiteBaseURL, "/")
	if base == "" || slug == "" {
		s.logger.Debug("research done but no link to set", "source", source, "id", id, "slug", slug)
		return
	}
	link := base + "/digests/" + url.PathEscape(slug)
	if err := s.telegram.SetPostButtonURL(ctx, messageID, telegram.ResearchLinkText, link); err != nil {
		s.logger.Warn("could not turn the research button into a link", "source", source, "id", id, "msg_id", messageID, "err", err)
	}
}

// toastFor words the answer to a press. An Existing request is described by
// its status; a status this code does not know reads as "in progress", the
// only state from which it can still change.
func toastFor(req domain.ResearchRequest, outcome domain.ResearchOutcome, userLimit int) string {
	switch outcome {
	case domain.ResearchCreated:
		return toastCreated
	case domain.ResearchExisting:
		switch req.Status {
		case domain.ResearchDone:
			return toastDone
		case domain.ResearchFailed:
			return toastFailed
		}
		return toastInProgress
	case domain.ResearchLimited:
		return toastLimited
	case domain.ResearchUserLimited:
		return userLimitedToast(userLimit)
	case domain.ResearchUnknownStory:
		return toastUnknown
	case domain.ResearchDisabled:
		return toastDisabled
	}
	return toastUnavailable
}

func userLimitedToast(limit int) string {
	if limit <= 0 {
		return "Вы уже исчерпали свой лимит разборов на сегодня — попробуйте завтра."
	}
	return fmt.Sprintf("Вы уже заказали %d %s сегодня — попробуйте завтра.",
		limit, pluralRu(limit, "разбор", "разбора", "разборов"))
}

// pluralRu picks the Russian noun form for n: 1, 21, 101 → one; 2–4, 22–24 →
// few; everything else (0, 5–20, 25–30, 111–114…) → many.
func pluralRu(n int, one, few, many string) string {
	if n < 0 {
		n = -n
	}
	switch n10, n100 := n%10, n%100; {
	case n10 == 1 && n100 != 11:
		return one
	case n10 >= 2 && n10 <= 4 && (n100 < 12 || n100 > 14):
		return few
	}
	return many
}
