// Package research turns a press of «Разбор и подкаст» (under a channel post
// or on the site's story page) into a deep dive into that one story.
//
// A press must be answered within Telegram's ~15 s callback window, and the
// research takes 10–15 minutes, so the two are split: Service records the
// request (database only, caps applied atomically by the store) and wakes
// the Worker, which works the requests one at a time in the background. The
// deep dive is stored as a digest of kind story, so the podcast worker makes
// its episode like any digest's.
package research

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"hackernews-summarizator/internal/domain"
)

// RequestStore records requests; store.ResearchStore implements it.
type RequestStore interface {
	RequestResearch(ctx context.Context, source, externalID, via string, requesterID int64, dailyLimit, userDailyLimit, siteDailyLimit int) (domain.ResearchRequest, domain.ResearchOutcome, error)
	ResearchFor(ctx context.Context, source, externalID string) (domain.ResearchRequest, bool, error)
}

// ServiceConfig tunes the service. Zero limits take the defaults below.
type ServiceConfig struct {
	Enabled        bool // RESEARCH_ENABLED; off, every request is ResearchDisabled
	DailyLimit     int  // RESEARCH_DAILY_LIMIT: requests in any 24 h, from anyone
	UserDailyLimit int  // RESEARCH_USER_DAILY_LIMIT: requests of one Telegram user in any 24 h
	SiteDailyLimit int  // RESEARCH_SITE_DAILY_LIMIT: requests from the site in any 24 h
}

// Defaults of ServiceConfig. A deep dive costs ~15 minutes of the writer and
// the judge plus an episode's TTS, and anyone in the channel may press.
const (
	DefaultDailyLimit     = 10
	DefaultUserDailyLimit = 3
	// DefaultSiteDailyLimit keeps the site's anonymous POST from spending
	// the budget the channel's readers share (see RequestResearch): with the
	// defaults, Telegram presses keep at least 6 of the 10.
	DefaultSiteDailyLimit = 4
)

// maxIDLen bounds a source or story id before it reaches the database. Real
// ids are short (HN's are 8 digits); anything longer is junk from a crafted
// callback or URL, and cannot name a stored story.
const maxIDLen = 128

// Service takes research requests for the bot and the site. A nil *Service is
// valid and behaves as switched off, so both can hold one unconditionally.
type Service struct {
	cfg    ServiceConfig
	store  RequestStore
	notify func()
	logger *slog.Logger
}

// NewService wires the service. notify wakes the worker after a request is
// created (Worker.Notify); it must not block, and may be nil.
func NewService(cfg ServiceConfig, st RequestStore, notify func(), logger *slog.Logger) *Service {
	if cfg.DailyLimit <= 0 {
		cfg.DailyLimit = DefaultDailyLimit
	}
	if cfg.UserDailyLimit <= 0 {
		cfg.UserDailyLimit = DefaultUserDailyLimit
	}
	if cfg.SiteDailyLimit <= 0 {
		cfg.SiteDailyLimit = DefaultSiteDailyLimit
	}
	if logger == nil {
		logger = slog.Default()
	}
	if notify == nil {
		notify = func() {}
	}
	return &Service{cfg: cfg, store: st, notify: notify, logger: logger}
}

// Enabled reports whether requests are taken.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg.Enabled && s.store != nil
}

// Request asks for the deep dive into story source/externalID. It only
// touches the database, so it answers in milliseconds: the bot must answer
// the press within Telegram's callback window. via is
// domain.ResearchViaTelegram (requesterID is the pressing user, whose own cap
// applies) or domain.ResearchViaSite (no user; the site's own cap and the
// global one: an anonymous POST must not use up the channel's budget). A story
// that is not stored is ResearchUnknownStory; the store checks it in the same
// transaction as the caps. The request is returned as it stands after the
// call (see store.ResearchStore.RequestResearch).
func (s *Service) Request(ctx context.Context, source, externalID, via string, requesterID int64) (domain.ResearchRequest, domain.ResearchOutcome, error) {
	if !s.Enabled() {
		return domain.ResearchRequest{}, domain.ResearchDisabled, nil
	}
	switch via {
	case domain.ResearchViaTelegram:
	case domain.ResearchViaSite:
		requesterID = 0 // the site has no user to cap
	default:
		return domain.ResearchRequest{}, 0, fmt.Errorf("research request: unknown channel %q", via)
	}
	source, externalID = strings.TrimSpace(source), strings.TrimSpace(externalID)
	log := s.logger.With("story", source+":"+externalID, "via", via, "requester", requesterID)
	if !validID(source) || !validID(externalID) {
		log.Info("research: request for a malformed story id refused")
		return domain.ResearchRequest{}, domain.ResearchUnknownStory, nil
	}

	req, outcome, err := s.store.RequestResearch(ctx, source, externalID, via, requesterID,
		s.cfg.DailyLimit, s.cfg.UserDailyLimit, s.cfg.SiteDailyLimit)
	if err != nil {
		log.Error("research: could not record the request", "err", err)
		return domain.ResearchRequest{}, 0, fmt.Errorf("research request %s/%s: %w", source, externalID, err)
	}
	log.Info("research: requested", "outcome", outcome.String(), "status", req.Status,
		"daily_limit", s.cfg.DailyLimit, "user_daily_limit", s.cfg.UserDailyLimit, "site_daily_limit", s.cfg.SiteDailyLimit)
	if outcome == domain.ResearchCreated {
		s.notify()
	}
	return req, outcome, nil
}

// Status returns the story's request, ok=false when nobody asked for one. It
// answers with the feature switched off too, so the site keeps linking the
// deep dives written before; only a nil Service or store knows none.
func (s *Service) Status(ctx context.Context, source, externalID string) (domain.ResearchRequest, bool, error) {
	if s == nil || s.store == nil {
		return domain.ResearchRequest{}, false, nil
	}
	source, externalID = strings.TrimSpace(source), strings.TrimSpace(externalID)
	if !validID(source) || !validID(externalID) {
		return domain.ResearchRequest{}, false, nil
	}
	req, ok, err := s.store.ResearchFor(ctx, source, externalID)
	if err != nil {
		return domain.ResearchRequest{}, false, fmt.Errorf("research status %s/%s: %w", source, externalID, err)
	}
	return req, ok, nil
}

func validID(s string) bool {
	return s != "" && len(s) <= maxIDLen
}
