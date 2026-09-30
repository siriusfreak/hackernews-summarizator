package podcast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store"
	"hackernews-summarizator/internal/tts"
)

// Publisher posts a rendered episode. *telegram.Client implements it.
type Publisher interface {
	SendAudio(ctx context.Context, a telegram.Audio) (int64, error)
}

// WorkerConfig tunes the worker. Zero fields take the defaults below.
type WorkerConfig struct {
	Dir         string         // where the MP3s live (PODCAST_DIR); the site serves them from here
	SiteBaseURL string         // for digests stored without a URL
	Show        Show           // host names for the caption, show name as performer and album
	Location    *time.Location // the digest's time zone, for the ID3 date; nil = UTC

	Lookback      time.Duration   // only digests published this recently get an episode (12h)
	AnnounceGrace time.Duration   // wait for a missing announcement id this long (15m)
	PollInterval  time.Duration   // queue poll between wake-ups (2m)
	JobTimeout    time.Duration   // one render or one upload (45m)
	MaxAttempts   int             // failures before a podcast is marked failed (4)
	Backoff       []time.Duration // wait after the 1st, 2nd, … failure (5m, 15m, 45m; the last repeats)
}

// Worker defaults.
const (
	// defaultLookback: an episode posted later than this under its digest is
	// stale news, so a digest older than this gets no (more) attempts. It
	// also bounds how long a TTS outage is waited out. (The digests from
	// before the switch-on are kept out by the migration's seed.)
	defaultLookback = 12 * time.Hour
	// defaultAnnounceGrace: the digest generator stores the announcement id
	// right after posting it; a digest still without one after this long had
	// its announcement fail, and its episode goes out standalone.
	defaultAnnounceGrace = 15 * time.Minute
	defaultPollInterval  = 2 * time.Minute
	// defaultJobTimeout bounds one attempt. A render takes ~3 minutes (script
	// ~2, audio ~1); the margin covers a slow shared GPU and LLM fallbacks.
	defaultJobTimeout  = 45 * time.Minute
	defaultMaxAttempts = 4
	// leaseSlack is added to the job timeout to make a claim's lease: the
	// claim (atomic in the store) keeps another replica (a rolling update
	// overlaps two pods) off the job, and each stage — the render, then the
	// upload — takes a fresh lease, so the lease outlasts the stage's
	// timeout and the save after it. Should a lease still run out (a frozen
	// process), the store refuses the late worker's writes, and a late render
	// is not posted.
	leaseSlack = 5 * time.Minute
	// ttsRetryWait: a TTS outage is waited out in steps of this, without
	// counting attempts. The TTS pod's cold start takes ~6 minutes (tts
	// client), so one step covers a restart; a step costs one GET of the
	// voice list, not an LLM script.
	ttsRetryWait = 10 * time.Minute
	// ttsOutagePrefix starts last_error when a job waits for the TTS; the
	// next attempt then renders the stored script instead of paying for a
	// new one.
	ttsOutagePrefix = "tts unavailable: "
	// fileVanishedPrefix starts last_error when a rendered file was gone
	// before its upload; its script, which rendered fine, is rendered again.
	fileVanishedPrefix = "file vanished: "
	// maxJobsPerDrain stops a runaway loop (a store that never records
	// progress) from spinning; the next poll continues.
	maxJobsPerDrain = 20
	// staleTempAge: temporary encodes older than this belong to a crashed
	// run, not to a render in progress on another replica.
	staleTempAge = 2 * time.Hour
	// saveTimeout bounds one state write, which also runs after shutdown.
	saveTimeout = 10 * time.Second
	// maxCaptionTitleRunes keeps the caption far below Telegram's 1024.
	maxCaptionTitleRunes = 300
)

var defaultBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

// Worker renders and posts one episode per digest in the background. It is a
// queue over the podcasts table: a digest gets a row, the row moves pending →
// rendered → published, and failures wait out a backoff in next_attempt_at,
// so a restart resumes where the last run stopped. Rendering and posting are
// separate states: a failed upload retries the upload alone, not the LLM
// script and the TTS. Every stage runs under a claim on the row
// (store.PodcastStore), so replicas that overlap in a rolling update do not
// both render or post an episode. What no claim can cover is an upload that
// Telegram accepted just as shutdown cut off its answer: the job is released
// and posted again.
type Worker struct {
	cfg    WorkerConfig
	store  store.PodcastStore
	pub    Publisher
	logger *slog.Logger
	wake   chan struct{}
	now    func() time.Time
	// produce makes the MP3 at dst; Produce with the worker's writer and
	// renderer, replaced in tests.
	produce func(ctx context.Context, d domain.Digest, tags audio.Tags, dst string) (Result, error)
	// produceScript renders a stored script to dst: ProduceScript with the
	// worker's renderer, replaced in tests.
	produceScript func(ctx context.Context, s Script, tags audio.Tags, dst string) (Result, error)
	// ttsReady is a cheap check that the TTS answers (its voice list), or
	// nil when the renderer's speaker has none. Replaced in tests.
	ttsReady func(ctx context.Context) error
}

// NewWorker wires the worker. w and r make the episode; pub posts it.
func NewWorker(cfg WorkerConfig, st store.PodcastStore, w *Writer, r *Renderer, pub Publisher, logger *slog.Logger) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Lookback <= 0 {
		cfg.Lookback = defaultLookback
	}
	if cfg.AnnounceGrace <= 0 {
		cfg.AnnounceGrace = defaultAnnounceGrace
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = defaultJobTimeout
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultMaxAttempts
	}
	if len(cfg.Backoff) == 0 {
		cfg.Backoff = defaultBackoff
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	return &Worker{
		cfg:    cfg,
		store:  st,
		pub:    pub,
		logger: logger,
		wake:   make(chan struct{}, 1),
		now:    time.Now,
		produce: func(ctx context.Context, d domain.Digest, tags audio.Tags, dst string) (Result, error) {
			return Produce(ctx, d, w, r, tags, dst)
		},
		produceScript: func(ctx context.Context, s Script, tags audio.Tags, dst string) (Result, error) {
			return ProduceScript(ctx, s, r, tags, dst)
		},
		ttsReady: speakerReady(r),
	}
}

// speakerReady returns r's TTS check, Renderer.Preflight: an unreachable
// service wraps tts.ErrUnavailable, a quirk of the voices endpoint passes,
// and a speaker without a voice list always passes.
func speakerReady(r *Renderer) func(context.Context) error {
	if r == nil {
		return nil
	}
	return r.Preflight
}

// Notify wakes the worker for a new digest. It never blocks, and wake-ups
// that arrive while one is pending coalesce into it: the digest generator
// calls it synchronously at the end of its run.
func (w *Worker) Notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run works the queue until ctx is done: at start, on every Notify and every
// poll interval. One job runs at a time: daily digests first, then the
// oldest (see store.PodcastStore.PodcastQueue — deep-dive episodes take
// ~12.5 minutes each and could otherwise hold the evening's episode back).
func (w *Worker) Run(ctx context.Context) {
	w.logger.Info("podcast: worker started", "dir", w.cfg.Dir, "lookback", w.cfg.Lookback,
		"announce_grace", w.cfg.AnnounceGrace, "poll", w.cfg.PollInterval, "job_timeout", w.cfg.JobTimeout,
		"max_attempts", w.cfg.MaxAttempts, "backoff", w.cfg.Backoff)
	w.removeStaleTemp()

	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()
	for {
		w.drain(ctx)
		select {
		case <-ctx.Done():
			w.logger.Info("podcast: worker stopped")
			return
		case <-ticker.C:
		case <-w.wake:
		}
	}
}

// drain processes due jobs until the queue is empty or progress cannot be
// recorded.
func (w *Worker) drain(ctx context.Context) {
	for range maxJobsPerDrain {
		if ctx.Err() != nil {
			return
		}
		jobs, err := w.store.PodcastQueue(ctx, w.now().Add(-w.cfg.Lookback), w.cfg.AnnounceGrace, 1)
		if err != nil {
			if ctx.Err() == nil {
				w.logger.Error("podcast: reading the queue failed", "err", err)
			}
			return
		}
		if len(jobs) == 0 {
			return
		}
		if !w.process(ctx, jobs[0]) {
			return
		}
	}
}

// process moves one job forward as far as it goes. It returns false when the
// job could not be claimed or its state could not be saved, so the caller
// stops instead of picking the same job up again at once.
func (w *Worker) process(ctx context.Context, job store.PodcastJob) bool {
	d := job.Digest
	log := w.logger.With("digest_id", d.ID, "slug", d.Slug)

	// Claim the job (creating its row). The queue read is only a snapshot:
	// another replica may have read the same job, and the claim decides
	// which of the two works on it.
	p, ok, err := w.store.ClaimPodcast(ctx, d.ID, w.lease())
	if err != nil {
		if ctx.Err() == nil {
			log.Error("podcast: could not claim job", "err", err)
		}
		return false
	}
	if !ok {
		// Claimed by another replica after our queue read: it is no longer
		// due, so the next queue read moves on.
		log.Info("podcast: job claimed by another worker, skipped")
		return true
	}

	switch p.Status {
	case domain.PodcastPending:
		p, rendered, progressed := w.render(ctx, d, p, log)
		if !rendered {
			return progressed
		}
		return w.publish(ctx, d, p, log)
	case domain.PodcastRendered:
		return w.publish(ctx, d, p, log)
	default:
		// A claim only takes pending and rendered rows.
		log.Warn("podcast: unexpected status claimed, skipped", "status", p.Status)
		return w.release(ctx, p, log)
	}
}

// lease is how long a claim keeps other replicas off a job: one stage's
// timeout plus the slack for the save after it.
func (w *Worker) lease() time.Duration {
	return w.cfg.JobTimeout + leaseSlack
}

// render produces the MP3. rendered is true once the row says so; otherwise
// progressed says whether the outcome (a failure and its backoff) was saved,
// or is another worker's to save, and the queue may move on.
func (w *Worker) render(ctx context.Context, d domain.Digest, p domain.Podcast, log *slog.Logger) (_ domain.Podcast, rendered, progressed bool) {
	// Ask the TTS first: with it down, the LLM script (5–10 writer calls, 5
	// judge calls, ~2 minutes) would be paid for only to fail within seconds
	// of the first chunk.
	if w.ttsReady != nil {
		if err := w.ttsReady(ctx); err != nil {
			switch {
			case ctx.Err() != nil:
				w.release(ctx, p, log)
				return p, false, false
			case errors.Is(err, tts.ErrUnavailable):
				if !reusableAfter(p.LastError) {
					// Only a script whose render the services cut short may be
					// rendered again (reusableScript); one kept from any other
					// failure must not pass for it.
					p.Script = ""
				}
				return p, false, w.waitForTTS(ctx, d, p, err, log)
			default:
				// Not an outage: a host's voice missing from the server, which
				// Produce's own preflight turns into a failed attempt before any
				// LLM call. A check failing for its own reasons must not block
				// rendering; a real outage fails the render instead.
				log.Warn("podcast: tts health check failed; rendering anyway", "err", err)
			}
		}
	}

	jobCtx, cancel := context.WithTimeout(ctx, w.cfg.JobTimeout)
	defer cancel()

	d.URL = w.digestURL(d)
	name := FileName(d)
	dst := filepath.Join(w.cfg.Dir, name)
	tags := EpisodeTags(d, w.cfg.Show.Name, w.cfg.Location)

	var res Result
	var err error
	if s, ok := w.reusableScript(p, log); ok {
		log.Info("podcast: rendering the stored script", "file", name, "attempt", p.Attempts+1, "turns", s.NumTurns())
		res, err = w.produceScript(jobCtx, s, tags, dst)
	} else {
		log.Info("podcast: rendering", "file", name, "attempt", p.Attempts+1)
		res, err = w.produce(jobCtx, d, tags, dst)
	}
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down is not the job's fault: give it back untouched.
			w.release(ctx, p, log)
			return p, false, false
		}
		// This attempt's script, kept for a look at what failed to render or
		// to render it again; none when the attempt stopped before one was
		// written, so an older script cannot pass for this attempt's.
		p.Script = res.Script.String()
		// The job's own timeout is a failure of the job, whatever the TTS
		// client made of it.
		if errors.Is(err, tts.ErrUnavailable) && jobCtx.Err() == nil {
			return p, false, w.waitForTTS(ctx, d, p, err, log)
		}
		// last_error starts with the stage (Result.Stage) the attempt failed
		// in, which tells the next attempt whether the script may be reused.
		return p, false, w.fail(ctx, p, cmp.Or(res.Stage, "produce"), err, log)
	}

	p.Status = domain.PodcastRendered
	p.Attempts = 0 // the publish stage gets its own budget
	p.LastError = ""
	p.FileName = name
	p.DurationSec = int(math.Round(res.Duration.Seconds()))
	p.SizeBytes = res.SizeBytes
	p.Script = res.Script.String()
	// The upload follows in this same pass, under a fresh lease: saved as due
	// now, the rendered row would be claimed and posted by another replica
	// while this one is still uploading it. Saved on shutdown too, or the
	// finished MP3 would be thrown away and rendered again from a new script.
	if err := w.save(ctx, p, w.lease(), log); err != nil {
		// Not recorded: the next attempt renders again and overwrites the
		// file. Claimed by another worker: the job is that one's now, and
		// this late render must not be posted next to its episode.
		return p, false, mayGoOn(err)
	}
	rs := res.RenderStats
	log.Info("podcast: rendered", "file", name, "duration", res.Duration.Round(time.Second), "size", res.SizeBytes,
		"turns", res.Script.NumTurns(), "runes", res.Script.Runes(), "chunks", rs.Chunks, "retries", rs.Retries,
		"dropped", rs.DroppedChunks, "write_time", res.WriteTime.Round(time.Second),
		"render_time", res.RenderTime.Round(time.Second), "encode_time", res.EncodeTime.Round(time.Second))
	return p, true, true
}

// reusableScript returns the stored script when the last attempt failed for
// reasons outside it (reusableAfter): the writer had finished it and it was
// paid for. After any other failure the script may be what failed, so a new
// one is written.
func (w *Worker) reusableScript(p domain.Podcast, log *slog.Logger) (Script, bool) {
	if p.Script == "" || !reusableAfter(p.LastError) {
		return Script{}, false
	}
	s, err := ParseScript(p.Script, w.cfg.Show)
	if err != nil {
		log.Warn("podcast: the stored script does not parse; writing a new one", "err", err)
		return Script{}, false
	}
	return s, true
}

// reusableAfter reports whether the failure lastError records leaves the
// stored script fit to render again as is: the TTS cut its render short
// (ttsOutagePrefix), the render or the encode failed for reasons outside the
// script (ScriptReusable of the stage fail recorded), or the rendered file
// vanished before its upload. It is false after the writer's failures and
// after a script the TTS could not say (StageScript).
func reusableAfter(lastError string) bool {
	if strings.HasPrefix(lastError, ttsOutagePrefix) || strings.HasPrefix(lastError, fileVanishedPrefix) {
		return true
	}
	stage, _, ok := strings.Cut(lastError, ": ")
	return ok && ScriptReusable(stage)
}

// waitForTTS puts the job back until the TTS may be up again, without
// counting an attempt. An outage of the shared GPU service is not the
// digest's fault, and counted like any failure it used up the whole budget
// (backoff 5, 15, 45 minutes) in ~70 minutes, after which the episode was
// lost for good. The lookback bounds the wait instead: once the next try
// would fall outside it, the job gives up.
func (w *Worker) waitForTTS(ctx context.Context, d domain.Digest, p domain.Podcast, err error, log *slog.Logger) bool {
	p.LastError = ttsOutagePrefix + err.Error()
	if w.now().Add(ttsRetryWait).After(d.PublishedAt.Add(w.cfg.Lookback)) {
		p.Status = domain.PodcastFailed
		log.Error("podcast: giving up, the tts stayed unavailable until the digest left the lookback",
			"lookback", w.cfg.Lookback, "err", err)
		return mayGoOn(w.save(ctx, p, 0, log))
	}
	log.Warn("podcast: tts unavailable, will retry without counting an attempt", "retry_in", ttsRetryWait,
		"script_kept", p.Script != "", "err", err)
	return mayGoOn(w.save(ctx, p, ttsRetryWait, log))
}

// publish posts the rendered MP3 as a reply to the digest's announcement, or
// only records it when the episode belongs on the site alone (siteOnly).
func (w *Worker) publish(ctx context.Context, d domain.Digest, p domain.Podcast, log *slog.Logger) bool {
	data, err := w.readEpisode(p.FileName)
	if errors.Is(err, fs.ErrNotExist) {
		// The row outlived its file (a lost volume, a manual cleanup): render
		// it again rather than failing uploads of nothing.
		log.Warn("podcast: rendered file is gone, rendering again", "file", p.FileName)
		p.Status = domain.PodcastPending
		p.LastError = fileVanishedPrefix + fmt.Sprintf("%q was gone before it was posted; rendering it again", p.FileName)
		p.FileName, p.DurationSec, p.SizeBytes = "", 0, 0
		return mayGoOn(w.save(ctx, p, 0, log))
	}
	if err != nil {
		return w.fail(ctx, p, "publish", err, log)
	}

	dur := time.Duration(p.DurationSec) * time.Second
	var msgID int64 // stays 0 for an episode that is on the site alone
	if siteOnly(d) {
		log.Info("podcast: deep dive without a channel post; the episode stays on the site", "file", p.FileName)
	} else {
		jobCtx, cancel := context.WithTimeout(ctx, w.cfg.JobTimeout)
		msgID, err = w.pub.SendAudio(jobCtx, telegram.Audio{
			FileName:    p.FileName,
			Data:        data,
			Title:       d.Title,
			Performer:   w.cfg.Show.Name,
			DurationSec: p.DurationSec,
			Caption:     FramingFor(d.Kind).Caption(d.Title, w.digestURL(d), w.cfg.Show, dur),
			Thumbnail:   Cover(),
			ReplyTo:     d.AnnounceMessageID,
		})
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return w.release(ctx, p, log)
			}
			return w.fail(ctx, p, "publish", err, log)
		}
	}

	p.Status = domain.PodcastPublished
	p.TelegramMsgID = msgID
	p.LastError = ""
	// The episode is out now (in the channel, or on the site alone): losing
	// this write would post it again, so it gets a few tries and survives
	// shutdown.
	for try := 1; ; try++ {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		err = w.store.SavePodcast(saveCtx, p, 0)
		cancel()
		if err == nil || errors.Is(err, store.ErrNotClaimed) || try == 3 {
			break
		}
		time.Sleep(time.Duration(try) * 2 * time.Second)
	}
	switch {
	case errors.Is(err, store.ErrNotClaimed):
		// The store records a published episode whoever holds the claim, so
		// only an already published row refuses it: another worker posted
		// the episode as well.
		log.Error("podcast: posted, but another worker had already published it; the episode is in the channel twice",
			"message_id", msgID)
		return true
	case err != nil:
		log.Error("podcast: posted but could not record it; it may be posted again", "message_id", msgID, "err", err)
		return false
	}
	log.Info("podcast: published", "message_id", msgID, "reply_to", d.AnnounceMessageID, "file", p.FileName,
		"duration", dur, "size", len(data), "kind", d.Kind, "site_only", siteOnly(d))
	return true
}

// siteOnly reports whether d's episode stays off the channel. A deep dive
// with no announcement is about a story that has no channel post (requested
// on the site, or posted before the posts' ids were recorded) or whose
// announcement failed; a standalone episode about one story would appear in
// the channel with nothing above it to say which. A daily digest without an
// announcement still gets its standalone episode: the channel is where the
// daily review lives.
func siteOnly(d domain.Digest) bool {
	return d.IsStory() && d.AnnounceMessageID == 0
}

// fail records a failed attempt with its backoff, or gives up after the
// last one. It reports whether the queue may move on.
func (w *Worker) fail(ctx context.Context, p domain.Podcast, stage string, err error, log *slog.Logger) bool {
	p.Attempts++
	p.LastError = err.Error()
	if !strings.HasPrefix(p.LastError, stage+": ") { // render errors name their stage already
		p.LastError = stage + ": " + p.LastError
	}
	var retryIn time.Duration
	if p.Attempts >= w.cfg.MaxAttempts {
		p.Status = domain.PodcastFailed
		log.Error("podcast: giving up", "stage", stage, "attempts", p.Attempts, "err", err)
	} else {
		retryIn = w.cfg.Backoff[min(p.Attempts, len(w.cfg.Backoff))-1]
		log.Warn("podcast: attempt failed, will retry", "stage", stage, "attempt", p.Attempts,
			"max_attempts", w.cfg.MaxAttempts, "retry_in", retryIn, "err", err)
	}
	return mayGoOn(w.save(ctx, p, retryIn, log))
}

// release hands a claimed job back unchanged, due now.
func (w *Worker) release(ctx context.Context, p domain.Podcast, log *slog.Logger) bool {
	return mayGoOn(w.save(ctx, p, 0, log))
}

// save writes the row even when ctx is already cancelled (shutdown): a
// forgotten failure would otherwise retry at once, a forgotten release would
// hold the job until its lease runs out, a forgotten render would be
// rendered again. store.ErrNotClaimed means the job is another worker's now.
func (w *Worker) save(ctx context.Context, p domain.Podcast, retryIn time.Duration, log *slog.Logger) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	err := w.store.SavePodcast(saveCtx, p, retryIn)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotClaimed):
		log.Warn("podcast: another worker has claimed the job meanwhile; leaving it to that one", "status", p.Status)
	default:
		log.Error("podcast: could not save state", "status", p.Status, "err", err)
	}
	return err
}

// mayGoOn reports whether the queue may move on after a save: the state was
// recorded, or it is no longer this worker's to record.
func mayGoOn(err error) bool {
	return err == nil || errors.Is(err, store.ErrNotClaimed)
}

func (w *Worker) readEpisode(name string) ([]byte, error) {
	if name == "" {
		return nil, fmt.Errorf("no file name recorded: %w", fs.ErrNotExist)
	}
	return os.ReadFile(filepath.Join(w.cfg.Dir, name))
}

func (w *Worker) digestURL(d domain.Digest) string {
	if d.URL != "" {
		return d.URL
	}
	return strings.TrimRight(w.cfg.SiteBaseURL, "/") + "/digests/" + d.Slug
}

// removeStaleTemp deletes temporary encodes left by a crashed run. Fresh ones
// may belong to another replica's render in progress and are kept.
func (w *Worker) removeStaleTemp() {
	if w.cfg.Dir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(w.cfg.Dir, ".*"+tempSuffix))
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && w.now().Sub(st.ModTime()) > staleTempAge {
			if err := os.Remove(m); err == nil {
				w.logger.Info("podcast: removed stale temporary file", "file", filepath.Base(m))
			}
		}
	}
}

// FileName is the episode's file name, "hn-digest-<slug>.mp3". Anything
// outside [a-z0-9-] in the slug becomes a dash, so the name always passes the
// site's check (^[a-z0-9][a-z0-9-]*\.mp3$).
func FileName(d domain.Digest) string {
	slug := d.Slug
	if slug == "" {
		slug = strconv.FormatInt(d.ID, 10)
	}
	b := []byte(strings.ToLower(slug))
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	return "hn-digest-" + string(b) + ".mp3"
}

// EpisodeCaption is the Telegram caption (HTML) of a daily episode:
//
//	<b>Подкаст: {title}</b>
//	{host A} и {host B} обсуждают выпуск, {N} мин.
//
//	<a href="{url}">Текст выпуска →</a>
//
// A deep dive's caption is FramingFor(d.Kind).Caption.
func EpisodeCaption(title, url string, show Show, duration time.Duration) string {
	return DailyFraming.Caption(title, url, show, duration)
}

// htmlEscaper covers what Telegram's HTML parse mode needs, plus the quote
// that would end the href attribute.
var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
