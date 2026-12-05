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
	"strconv"
	"strings"
	"syscall"
	"time"

	"hackernews-summarizator/internal/bot"
	"hackernews-summarizator/internal/config"
	"hackernews-summarizator/internal/digest"
	"hackernews-summarizator/internal/fetcher/github"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/model/provider"
	"hackernews-summarizator/internal/orchestrator"
	"hackernews-summarizator/internal/podcast"
	"hackernews-summarizator/internal/podcast/pipeline"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/report"
	"hackernews-summarizator/internal/research"
	"hackernews-summarizator/internal/source"
	"hackernews-summarizator/internal/source/feed"
	"hackernews-summarizator/internal/source/ghissues"
	"hackernews-summarizator/internal/source/ghtrending"
	"hackernews-summarizator/internal/source/hfpapers"
	"hackernews-summarizator/internal/source/hn"
	"hackernews-summarizator/internal/source/lemmy"
	"hackernews-summarizator/internal/source/lobsters"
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

		// Daily digests only: a story's deep dive published at 19:50 must
		// not make the 20:00 run skip (the store's LastDigestAt ignores them).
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

// runReportLoop posts the feed report at each REPORT_AT time. A restart near
// a scheduled minute cannot post twice: a report takes the stories it lists
// off the queue, so a second run finds nothing and posts nothing.
func runReportLoop(ctx context.Context, rep *report.Reporter, cfg *config.Config, logger *slog.Logger) {
	for {
		next, err := nextRun(time.Now().In(cfg.DigestLocation), cfg.ReportTimes, cfg.DigestLocation)
		if err != nil {
			logger.Error("report loop: bad REPORT_AT", "err", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		if err := rep.Run(ctx, time.Now()); err != nil && ctx.Err() == nil {
			logger.Error("report failed", "err", err)
		}
	}
}

// shutdownWait bounds how long shutdown waits for the podcast and research
// workers to hand their current jobs back; without the wait a job would stay
// claimed until its lease runs out (45+ minutes for the podcast, 35 for a
// research). One deadline covers both, well inside Kubernetes' default 30 s
// grace period: each hand-back is a single write capped at 10 s.
const shutdownWait = 20 * time.Second

// newPodcastWorker builds the podcast worker. It returns nil when the episode
// directory cannot be created or the pipeline cannot be built: the digest, the
// deep dives and the site must not depend on the podcast.
func newPodcastWorker(cfg *config.Config, st *postgres.Store, judge adkmodel.LLM, pub *telegram.Client, logger *slog.Logger) *podcast.Worker {
	if err := os.MkdirAll(cfg.PodcastDir, 0o755); err != nil {
		logger.Error("podcast disabled: cannot create its directory", "dir", cfg.PodcastDir, "err", err)
		return nil
	}
	pl, err := pipeline.Build(cfg, judge, logger)
	if err != nil {
		logger.Error("podcast disabled: cannot build its pipeline", "err", err)
		return nil
	}
	worker := podcast.NewWorker(podcast.WorkerConfig{
		Dir:         cfg.PodcastDir,
		SiteBaseURL: cfg.SiteBaseURL,
		Show:        pl.Show,
		Location:    cfg.DigestLocation,
		Lookback:    cfg.PodcastLookback,
	}, st, pl.Writer, pl.Renderer, pub, logger)

	whisper := cfg.WhisperBaseURL
	if whisper == "" {
		whisper = "off"
	}
	writerModel, judgeModel, fallbackModel := cfg.ModelNames()
	writerEffort, fallbackEffort := cfg.PodcastReasoningEffort, cfg.ReasoningEffort
	if cfg.UsesClaude() {
		writerEffort, fallbackEffort = cfg.ClaudeEffort, cfg.ClaudeEffort
	}
	logger.Info("podcast enabled", "dir", cfg.PodcastDir, "show", cfg.PodcastShowName,
		"hosts", cfg.PodcastHosts, "voices", cfg.PodcastVoices, "tts_profile", cfg.TTSProfile, "tts", cfg.TTSBaseURL,
		"tts_language", cfg.TTSLanguage,
		"whisper", whisper, "whisper_model", cfg.WhisperModel, "writer_model", writerModel,
		"writer_effort", writerEffort, "writer_fallback", fallbackModel,
		"writer_fallback_effort", fallbackEffort, "judge", judgeModel,
		"lookback", cfg.PodcastLookback)
	return worker
}

// app is the service's long-running parts, wired from the configuration by
// build and run by start. The split lets the end-to-end test run exactly
// this wiring against a fake Bot API.
type app struct {
	cfg    *config.Config
	store  *postgres.Store
	logger *slog.Logger

	publisher *telegram.Client
	orch      *orchestrator.Orchestrator
	// digest writes the daily digest and the deep dives. It is built when
	// either is on; the daily loop only runs with DIGEST_ENABLED.
	digest *digest.Generator
	// podcast is nil with PODCAST_ENABLED off or an unusable PODCAST_DIR.
	podcast *podcast.Worker
	// research is always set: switched off it answers every press with
	// ResearchDisabled, and it still reports the deep dives written before,
	// so the site keeps linking them.
	research *research.Service
	// researchWorker is nil with RESEARCH_ENABLED off: requests stay queued
	// until the feature is switched on again.
	researchWorker *research.Worker
	// report is nil without REPORT_AT: the feed then posts each story.
	report *report.Reporter
	// bot is nil when TELEGRAM_CHAT_ID is not numeric.
	bot *bot.Service
	web http.Handler
}

// build wires the service. Nothing runs and nothing is contacted until
// start. tgOpts reach the Telegram client (the end-to-end test points it at
// a fake Bot API with telegram.WithAPIBase).
func build(cfg *config.Config, st *postgres.Store, logger *slog.Logger, tgOpts ...telegram.Option) (*app, error) {
	a := &app{cfg: cfg, store: st, logger: logger}

	sources, err := buildSources(cfg, logger)
	if err != nil {
		return nil, err
	}
	infos := map[string]source.Info{}
	labels := map[string]string{}
	for _, src := range sources {
		i := source.InfoOf(src)
		infos[i.Name], labels[i.Name] = i, i.Label
	}

	tavilyClient := tavily.NewClient(cfg.TavilyAPIKey, logger)
	// A link into a GitHub repository is read as a repository (README, docs,
	// releases, commits, issues, the file tree) by the feed, the bot and the
	// deep dives; everything else, and a repository the API refuses, is
	// fetched by Tavily.
	repos := github.NewClient(cfg.GitHubToken, logger)
	contentFetcher := github.NewFetcher(repos, tavilyClient, logger)

	// Claude or an OpenAI-compatible provider (LLM_PROVIDER); each with the
	// fallback model behind it, which keeps the pipeline alive when the
	// configured model is missing from the provider, rejects our request
	// shape, refuses, or answers with nothing.
	llm := provider.Generator(cfg, logger)
	judge := provider.Judge(cfg, logger)

	summarizer, err := agent.New(llm, judge, tavilyClient, repos, cfg.SummaryLanguage, cfg.MaxToolCalls, logger)
	if err != nil {
		return nil, fmt.Errorf("init agent summarizer: %w", err)
	}

	// The research button goes under new feed posts only when a press will
	// be answered: the feature is on and the bot listener (the only reader
	// of button presses) can run. A button nobody answers leaves the reader
	// a spinner and then nothing.
	buttons := cfg.ResearchEnabled && listenerCanRun(cfg.TelegramChatID)
	if cfg.ResearchEnabled && !buttons {
		logger.Warn("research: no button under feed posts, the bot listener cannot run", "chat", cfg.TelegramChatID)
	}
	a.publisher = telegram.NewClientWithOptions(cfg.TelegramToken, cfg.TelegramChatID, cfg.SiteBaseURL, cfg.TelegramIVRHash,
		append([]telegram.Option{telegram.WithResearchButton(buttons), telegram.WithReportItems(st.ReportItems), telegram.WithSourceLabels(labels)}, tgOpts...)...)

	a.orch = orchestrator.New(sources, contentFetcher, summarizer, a.publisher, st, cfg.TopN, logger)
	if len(cfg.ReportTimes) > 0 {
		a.orch.QueueForReport()
		a.report = report.New(st, a.publisher, cfg.DigestLocation, infos, logger)
		a.report.ClassifyWith(report.NewLLMClassifier(llm, labels))
	}

	if cfg.PodcastEnabled {
		a.podcast = newPodcastWorker(cfg, st, judge, a.publisher, logger)
	} else {
		logger.Info("podcast disabled")
	}

	if a.report != nil && a.podcast != nil && cfg.ReportPodcast {
		a.report.PodcastWith(st, a.podcast.Notify, cfg.SiteBaseURL)
	}

	if cfg.DigestEnabled || cfg.ResearchEnabled {
		// The digest wants long prose, not deliberation: low reasoning effort
		// keeps the token budget for the article and cuts latency several-fold.
		a.digest = digest.New(llm, judge, tavilyClient, st, a.publisher, cfg.SummaryLanguage, cfg.SiteBaseURL, cfg.TelegramIVRHash, logger)
		a.digest.ReadReposWith(repos)
		if a.podcast != nil {
			// Start the episode right after the announcement instead of at
			// the next poll. The one generator writes the daily digest and
			// the deep dives, so both get their episode at once, and a deep
			// dive's announcement promises the podcast only with this hook.
			a.digest.OnPublished(a.podcast.Notify)
		}
	}

	var wake func()
	if cfg.ResearchEnabled {
		a.researchWorker = research.NewWorker(research.WorkerConfig{SiteBaseURL: cfg.SiteBaseURL},
			st, st, a.digest, a.publisher, logger)
		wake = a.researchWorker.Notify
	}
	a.research = research.NewService(research.ServiceConfig{
		Enabled:        cfg.ResearchEnabled,
		DailyLimit:     cfg.ResearchDailyLimit,
		UserDailyLimit: cfg.ResearchUserDailyLimit,
		SiteDailyLimit: cfg.ResearchSiteDailyLimit,
	}, st, wake, logger)

	// Web UI + API. The channel posts are teasers that link here. PodcastDir
	// is passed even with the podcast off, so episodes that already exist stay
	// playable if the feature is switched off later.
	a.web = web.NewServer(st, a.research, web.Assets(), cfg.SiteBaseURL, cfg.PodcastDir, logger).Handler()

	// On-demand bot listener — summarizes any URL posted in the configured
	// chat and answers the research button. Disabled if TELEGRAM_CHAT_ID isn't
	// numeric (e.g. @channelname), because we need a numeric id to match
	// incoming Chat.ID against an allowlist. Its replies are stored, so their
	// «Подробнее →» opens a page and their research button has a story.
	a.bot, err = bot.New(a.publisher, contentFetcher, summarizer, logger, bot.WithResearch(bot.ResearchConfig{
		Service:        a.research,
		SiteBaseURL:    cfg.SiteBaseURL,
		UserDailyLimit: cfg.ResearchUserDailyLimit,
	}), bot.WithStories(st))
	if err != nil {
		logger.Warn("bot listener disabled", "err", err)
	}
	return a, nil
}

// buildSources makes the sources SOURCES names, in its order. A feed list
// that does not load is an error: a typo in it must not silently drop
// every feed.
func buildSources(cfg *config.Config, logger *slog.Logger) ([]source.NewsSource, error) {
	var out []source.NewsSource
	for _, name := range cfg.Sources {
		switch name {
		case "hackernews":
			out = append(out, hn.NewSource(logger).WithMinPoints(cfg.HNMinPoints))
		case "lobsters":
			out = append(out, lobsters.New(cfg.LobstersMinScore))
		case "hfpapers":
			out = append(out, hfpapers.New(cfg.HFMinUpvotes))
		case "lemmy":
			cs, err := parseCommunities(cfg.LemmyCommunities)
			if err != nil {
				return nil, err
			}
			out = append(out, lemmy.New(cfg.LemmyInstance, cs))
		case "net4people":
			out = append(out, ghissues.New("net4people", "net4people", "net4people/bbs", cfg.GitHubToken))
		case "ghtrending":
			pages, err := ghtrending.ParsePages(cfg.GHTrending)
			if err != nil {
				return nil, fmt.Errorf("GH_TRENDING: %w", err)
			}
			out = append(out, ghtrending.New(pages))
		case "feeds":
			feeds, err := feed.Load(cfg.FeedsFile)
			if err != nil {
				return nil, err
			}
			for _, f := range feeds {
				out = append(out, f)
			}
		}
	}
	names := make([]string, 0, len(out))
	for _, s := range out {
		names = append(names, s.Name())
	}
	logger.Info("sources", "count", len(out), "names", names)
	return out, nil
}

// parseCommunities reads LEMMY_COMMUNITIES: "name@instance:minScore,...".
func parseCommunities(raw string) ([]lemmy.Community, error) {
	var out []lemmy.Community
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, min, ok := strings.Cut(part, ":")
		n, err := strconv.Atoi(min)
		if !ok || err != nil || !strings.Contains(name, "@") {
			return nil, fmt.Errorf("LEMMY_COMMUNITIES: %q is not name@instance:minScore", part)
		}
		out = append(out, lemmy.Community{Name: name, MinScore: n})
	}
	return out, nil
}

// listenerCanRun reports whether bot.New will accept the chat id: the
// listener matches presses and messages against it numerically.
func listenerCanRun(chatID string) bool {
	_, err := strconv.ParseInt(chatID, 10, 64)
	return err == nil
}

// start runs the background parts until ctx is done: the podcast and
// research workers, the daily digest loop and the bot listener. The returned
// wait blocks (up to shutdownWait) until the workers holding jobs have
// handed them back; call it after ctx is cancelled and before the store
// closes.
func (a *app) start(ctx context.Context) (wait func()) {
	var stopped []<-chan struct{}
	run := func(fn func(context.Context)) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn(ctx)
		}()
		stopped = append(stopped, done)
	}

	if a.podcast != nil {
		run(a.podcast.Run)
	}
	if a.researchWorker != nil {
		run(a.researchWorker.Run)
		a.logger.Info("research enabled", "daily_limit", a.cfg.ResearchDailyLimit,
			"user_daily_limit", a.cfg.ResearchUserDailyLimit, "site_daily_limit", a.cfg.ResearchSiteDailyLimit,
			"podcast", a.podcast != nil, "bot", a.bot != nil)
	} else {
		a.logger.Info("research disabled")
	}

	if a.cfg.DigestEnabled {
		go runDigestLoop(ctx, a.digest, a.store, a.cfg, a.logger)
		a.logger.Info("digest scheduled", "at", a.cfg.DigestTimes, "tz", a.cfg.DigestLocation.String())
	}

	if a.report != nil {
		go runReportLoop(ctx, a.report, a.cfg, a.logger)
		a.logger.Info("feed report scheduled", "at", a.cfg.ReportTimes, "tz", a.cfg.DigestLocation.String())
	}

	if a.bot != nil {
		go func() {
			if err := a.bot.Run(ctx); err != nil && ctx.Err() == nil {
				a.logger.Error("bot listener exited", "err", err)
			}
		}()
	}

	return func() {
		deadline := time.After(shutdownWait)
		for _, done := range stopped {
			select {
			case <-done:
			case <-deadline:
				a.logger.Warn("a worker did not stop in time; its job stays claimed until the lease runs out")
				return
			}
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

	a, err := build(cfg, st, logger)
	if err != nil {
		logger.Error("failed to wire the service", "err", err)
		os.Exit(1)
	}
	// Runs before the store closes (defers are LIFO): the workers hand their
	// current jobs back on the way out.
	wait := a.start(ctx)
	defer wait()

	websrv := &http.Server{
		Addr:              cfg.WebListenAddr,
		Handler:           a.web,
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

	llmProvider, effort := cfg.LLMProvider, cfg.ReasoningEffort
	if cfg.UsesClaude() {
		effort = cfg.ClaudeEffort
	}
	model, judge, fallback := cfg.ModelNames()
	logger.Info("starting summarizator", "interval", cfg.FetchInterval, "topN", cfg.TopN, "maxToolCalls", cfg.MaxToolCalls,
		"provider", llmProvider, "model", model, "judge", judge, "fallback", fallback, "effort", effort)

	if err := a.orch.Run(ctx); err != nil {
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
			if err := a.orch.Run(ctx); err != nil {
				logger.Error("run failed", "err", err)
			}
		}
	}
}
