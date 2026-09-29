package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"hackernews-summarizator/internal/bot"
	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/digest"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/model/openaicompat"
	"hackernews-summarizator/internal/orchestrator"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/hn"
	"hackernews-summarizator/internal/store/postgres"
	agent "hackernews-summarizator/internal/summarizer/agent"

	adkmodel "google.golang.org/adk/model"
	"hackernews-summarizator/internal/web"
)

// nextRun returns the soonest upcoming occurrence of any configured time.
func nextRun(now time.Time, times []string, loc *time.Location) (time.Time, error) {
	var best time.Time
	for _, t := range times {
		hour, minute, err := config.ParseHHMM(t)
		if err != nil {
			return time.Time{}, err
		}
		next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		if best.IsZero() || next.Before(best) {
			best = next
		}
	}
	if best.IsZero() {
		return time.Time{}, fmt.Errorf("no digest times configured")
	}
	return best, nil
}

// dedupWindow is how recently a digest must have run for the next firing to be
// skipped. It guards against a restart near a scheduled minute publishing twice,
// so it must stay well below the gap between two scheduled runs.
func dedupWindow(times []string, _ *time.Location) time.Duration {
	if len(times) < 2 {
		return 20 * time.Hour
	}
	var mins []int
	for _, t := range times {
		h, m, err := config.ParseHHMM(t)
		if err != nil {
			continue
		}
		mins = append(mins, h*60+m)
	}
	sort.Ints(mins)

	smallest := 24 * 60
	for i := range mins {
		gap := mins[(i+1)%len(mins)] - mins[i]
		if gap <= 0 {
			gap += 24 * 60 // wrap past midnight
		}
		if gap < smallest {
			smallest = gap
		}
	}
	return time.Duration(smallest/2) * time.Minute
}

// runDigestLoop fires the digest at each configured local time. It checks the
// store before running so a restart near a scheduled minute can't publish the
// same digest twice.
func runDigestLoop(ctx context.Context, gen *digest.Generator, st *postgres.Store, cfg *config.Config, logger *slog.Logger) {
	window := dedupWindow(cfg.DigestTimes, cfg.DigestLocation)
	logger.Info("digest loop started", "times", cfg.DigestTimes, "tz", cfg.DigestLocation.String(), "dedupWindow", window)

	for {
		next, err := nextRun(time.Now().In(cfg.DigestLocation), cfg.DigestTimes, cfg.DigestLocation)
		if err != nil {
			logger.Error("digest loop: bad DIGEST_AT", "err", err)
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}

		until := time.Now()
		// Cover everything since the previous digest so two runs a day don't
		// retell the same stories; fall back to 24h on the first run.
		since := until.Add(-24 * time.Hour)

		last, ok, err := st.LastDigestAt(ctx)
		if err != nil {
			logger.Warn("digest: could not read last digest, running anyway", "err", err)
		} else if ok {
			if time.Since(last) < window {
				logger.Info("digest: already published recently, skipping", "last", last, "window", window)
				continue
			}
			if last.After(since) {
				since = last
			}
		}

		if err := gen.Run(ctx, since, until); err != nil && ctx.Err() == nil {
			logger.Error("digest failed", "err", err)
		}
	}
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := postgres.NewStore(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to init store", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	sources := []source.NewsSource{
		hn.NewSource(logger),
	}

	tavilyClient := tavily.NewClient(cfg.TavilyAPIKey, logger)

	// withFallback keeps the pipeline alive when the configured model is missing
	// from the provider, rejects our request shape, or answers with nothing.
	modelOpts := []openaicompat.Option{
		openaicompat.WithReasoningEffort(cfg.ReasoningEffort),
		openaicompat.WithMaxTokens(cfg.ModelMaxTokens),
	}
	withFallback := func(id string) adkmodel.LLM {
		primary := openaicompat.New(cfg.NebiusAPIKey, id, cfg.NebiusBaseURL, modelOpts...)
		if cfg.FallbackModel == "" {
			return primary
		}
		return openaicompat.NewFallback(primary,
			openaicompat.New(cfg.NebiusAPIKey, cfg.FallbackModel, cfg.NebiusBaseURL, modelOpts...), logger)
	}

	llm := withFallback(cfg.NebiusModel)
	judge := withFallback(cfg.JudgeModel)

	summarizer, err := agent.New(llm, judge, tavilyClient, cfg.SummaryLanguage, cfg.MaxToolCalls, logger)
	if err != nil {
		logger.Error("failed to init agent summarizer", "err", err)
		os.Exit(1)
	}

	publisher := telegram.NewClient(cfg.TelegramToken, cfg.TelegramChatID, cfg.SiteBaseURL, cfg.TelegramIVRHash)

	orch := orchestrator.New(sources, tavilyClient, summarizer, publisher, st, cfg.TopN, logger)

	if cfg.DigestEnabled {
		// The digest wants long prose, not deliberation: low reasoning effort
		// keeps the token budget for the article and cuts latency several-fold.
		gen := digest.New(llm, judge, tavilyClient, st, publisher, cfg.SummaryLanguage, cfg.SiteBaseURL, cfg.TelegramIVRHash, logger)
		go runDigestLoop(ctx, gen, st, cfg, logger)
		logger.Info("digest scheduled", "at", cfg.DigestTimes, "tz", cfg.DigestLocation.String())
	}

	// Web UI + API. The channel posts are teasers that link here.
	websrv := &http.Server{
		Addr:              cfg.WebListenAddr,
		Handler:           web.NewServer(st, web.Assets(), cfg.SiteBaseURL, logger).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("web server listening", "addr", cfg.WebListenAddr, "site", cfg.SiteBaseURL)
		if err := websrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("web server stopped", "err", err)
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = websrv.Shutdown(shutdownCtx)
	}()

	// On-demand bot listener — summarizes any URL posted in the configured chat.
	// Falls back to "disabled" if TELEGRAM_CHAT_ID isn't numeric (e.g. @channelname),
	// because we need a numeric id to match incoming Chat.ID against an allowlist.
	listener, lerr := bot.New(publisher, tavilyClient, summarizer, logger)
	if lerr != nil {
		logger.Warn("bot listener disabled", "err", lerr)
	} else {
		go func() {
			if err := listener.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Error("bot listener exited", "err", err)
			}
		}()
	}

	logger.Info("starting summarizator", "interval", cfg.FetchInterval, "topN", cfg.TopN, "maxToolCalls", cfg.MaxToolCalls, "model", cfg.NebiusModel, "judge", cfg.JudgeModel)

	if err := orch.Run(ctx); err != nil {
		logger.Error("run failed", "err", err)
	}

	ticker := time.NewTicker(cfg.FetchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Info("shutting down")
			return
		case <-ticker.C:
			logger.Info("starting scheduled run")
			if err := orch.Run(ctx); err != nil {
				logger.Error("run failed", "err", err)
			}
		}
	}
}
