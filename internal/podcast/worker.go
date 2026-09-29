package podcast

import (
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
	"unicode/utf8"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store"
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
	// defaultLookback keeps the switch-on from back-filling the archive into
	// the channel: only the latest digest or two qualify.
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
	// leaseSlack is added to the job timeout when a job is claimed: another
	// replica (a rolling update overlaps two pods) skips the job until the
	// claim runs out, so it is never rendered or posted twice.
	leaseSlack = 5 * time.Minute
	// maxJobsPerDrain stops a runaway loop (a store that never records
	// progress) from spinning; the next poll continues.
	maxJobsPerDrain = 20
	// staleTempAge: temporary encodes older than this belong to a crashed
	// run, not to a render in progress on another replica.
	staleTempAge = 2 * time.Hour
	// maxCaptionTitleRunes keeps the caption far below Telegram's 1024.
	maxCaptionTitleRunes = 300
)

var defaultBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

// Worker renders and posts one episode per digest in the background. It is a
// queue over the podcasts table: a digest gets a row, the row moves pending →
// rendered → published, and failures wait out a backoff in next_attempt_at,
// so a restart resumes where the last run stopped. Rendering and posting are
// separate states: a failed upload retries the upload alone, not the LLM
// script and the TTS.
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
	}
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
// poll interval. One job runs at a time, oldest digest first.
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
// job's state could not be saved, so the caller stops instead of picking the
// same job up again at once.
func (w *Worker) process(ctx context.Context, job store.PodcastJob) bool {
	d := job.Digest
	p := job.Podcast
	p.DigestID = d.ID
	if p.Status == "" {
		p.Status = domain.PodcastPending
	}
	log := w.logger.With("digest_id", d.ID, "slug", d.Slug)

	// Claim the job (and create its row): next_attempt_at moves past the
	// job's timeout, so a second replica does not pick it up meanwhile.
	if err := w.store.SavePodcast(ctx, p, w.now().Add(w.cfg.JobTimeout+leaseSlack)); err != nil {
		log.Error("podcast: could not claim job", "err", err)
		return false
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
		// The queue only returns pending and rendered rows.
		log.Warn("podcast: unexpected status in queue, skipped", "status", p.Status)
		return w.release(ctx, p, log)
	}
}

// render produces the MP3. rendered is true once the row says so; otherwise
// progressed says whether the outcome (a failure and its backoff) was saved
// and the queue may move on.
func (w *Worker) render(ctx context.Context, d domain.Digest, p domain.Podcast, log *slog.Logger) (_ domain.Podcast, rendered, progressed bool) {
	jobCtx, cancel := context.WithTimeout(ctx, w.cfg.JobTimeout)
	defer cancel()

	d.URL = w.digestURL(d)
	name := FileName(d)
	dst := filepath.Join(w.cfg.Dir, name)
	log.Info("podcast: rendering", "file", name, "attempt", p.Attempts+1)

	res, err := w.produce(jobCtx, d, EpisodeTags(d, w.cfg.Show.Name, w.cfg.Location), dst)
	if err != nil {
		if ctx.Err() != nil {
			// Shutting down is not the job's fault: give it back untouched.
			w.release(ctx, p, log)
			return p, false, false
		}
		if s := res.Script.String(); s != "" {
			p.Script = s // kept for a look at what failed to render
		}
		return p, false, w.fail(ctx, p, "produce", err, log)
	}

	p.Status = domain.PodcastRendered
	p.Attempts = 0 // the publish stage gets its own budget
	p.LastError = ""
	p.FileName = name
	p.DurationSec = int(math.Round(res.Duration.Seconds()))
	p.SizeBytes = res.SizeBytes
	p.Script = res.Script.String()
	if err := w.store.SavePodcast(ctx, p, time.Time{}); err != nil {
		// The next attempt renders again; the file is simply overwritten.
		log.Error("podcast: rendered but could not record it", "err", err)
		return p, false, false
	}
	rs := res.RenderStats
	log.Info("podcast: rendered", "file", name, "duration", res.Duration.Round(time.Second), "size", res.SizeBytes,
		"turns", res.Script.NumTurns(), "runes", res.Script.Runes(), "chunks", rs.Chunks, "retries", rs.Retries,
		"dropped", rs.DroppedChunks, "write_time", res.WriteTime.Round(time.Second),
		"render_time", res.RenderTime.Round(time.Second), "encode_time", res.EncodeTime.Round(time.Second))
	return p, true, true
}

// publish posts the rendered MP3 as a reply to the digest's announcement.
func (w *Worker) publish(ctx context.Context, d domain.Digest, p domain.Podcast, log *slog.Logger) bool {
	data, err := w.readEpisode(p.FileName)
	if errors.Is(err, fs.ErrNotExist) {
		// The row outlived its file (a lost volume, a manual cleanup): render
		// it again rather than failing uploads of nothing.
		log.Warn("podcast: rendered file is gone, rendering again", "file", p.FileName)
		p.Status = domain.PodcastPending
		p.LastError = fmt.Sprintf("file %q vanished before it was posted; rendering again", p.FileName)
		p.FileName, p.DurationSec, p.SizeBytes = "", 0, 0
		return w.save(ctx, p, time.Time{}, log)
	}
	if err != nil {
		return w.fail(ctx, p, "publish", err, log)
	}

	jobCtx, cancel := context.WithTimeout(ctx, w.cfg.JobTimeout)
	defer cancel()
	dur := time.Duration(p.DurationSec) * time.Second
	msgID, err := w.pub.SendAudio(jobCtx, telegram.Audio{
		FileName:    p.FileName,
		Data:        data,
		Title:       d.Title,
		Performer:   w.cfg.Show.Name,
		DurationSec: p.DurationSec,
		Caption:     EpisodeCaption(d.Title, w.digestURL(d), w.cfg.Show, dur),
		Thumbnail:   Cover(),
		ReplyTo:     d.AnnounceMessageID,
	})
	if err != nil {
		if ctx.Err() != nil {
			return w.release(ctx, p, log)
		}
		return w.fail(ctx, p, "publish", err, log)
	}

	p.Status = domain.PodcastPublished
	p.TelegramMsgID = msgID
	p.LastError = ""
	// The episode is in the channel now: losing this write would post it
	// again, so it gets a few tries and survives shutdown.
	saveCtx := context.WithoutCancel(ctx)
	for try := 1; ; try++ {
		err = w.store.SavePodcast(saveCtx, p, time.Time{})
		if err == nil || try == 3 {
			break
		}
		time.Sleep(time.Duration(try) * 2 * time.Second)
	}
	if err != nil {
		log.Error("podcast: posted but could not record it; it may be posted again", "message_id", msgID, "err", err)
		return false
	}
	log.Info("podcast: published", "message_id", msgID, "reply_to", d.AnnounceMessageID, "file", p.FileName,
		"duration", dur, "size", len(data))
	return true
}

// fail records a failed attempt with its backoff, or gives up after the
// last one. It reports whether the row was saved.
func (w *Worker) fail(ctx context.Context, p domain.Podcast, stage string, err error, log *slog.Logger) bool {
	p.Attempts++
	p.LastError = stage + ": " + err.Error()
	var next time.Time
	if p.Attempts >= w.cfg.MaxAttempts {
		p.Status = domain.PodcastFailed
		log.Error("podcast: giving up", "stage", stage, "attempts", p.Attempts, "err", err)
	} else {
		wait := w.cfg.Backoff[min(p.Attempts, len(w.cfg.Backoff))-1]
		next = w.now().Add(wait)
		log.Warn("podcast: attempt failed, will retry", "stage", stage, "attempt", p.Attempts,
			"max_attempts", w.cfg.MaxAttempts, "retry_in", wait, "err", err)
	}
	return w.save(ctx, p, next, log)
}

// release hands a claimed job back unchanged, due now.
func (w *Worker) release(ctx context.Context, p domain.Podcast, log *slog.Logger) bool {
	return w.save(ctx, p, time.Time{}, log)
}

// save writes the row even when ctx is already cancelled (shutdown): a
// forgotten failure would otherwise retry at once, a forgotten release would
// hold the job until its claim runs out.
func (w *Worker) save(ctx context.Context, p domain.Podcast, next time.Time, log *slog.Logger) bool {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := w.store.SavePodcast(saveCtx, p, next); err != nil {
		log.Error("podcast: could not save state", "status", p.Status, "err", err)
		return false
	}
	return true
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

// EpisodeCaption is the Telegram caption (HTML) of an episode:
//
//	<b>Подкаст: {title}</b>
//	{host A} и {host B} обсуждают выпуск, {N} мин.
//
//	<a href="{url}">Текст выпуска →</a>
func EpisodeCaption(title, url string, show Show, duration time.Duration) string {
	if utf8.RuneCountInString(title) > maxCaptionTitleRunes {
		title = string([]rune(title)[:maxCaptionTitleRunes]) + "…"
	}
	minutes := max(1, int(math.Round(duration.Minutes())))
	return fmt.Sprintf("<b>Подкаст: %s</b>\n%s и %s обсуждают выпуск, %d мин.\n\n<a href=\"%s\">Текст выпуска →</a>",
		htmlEscaper.Replace(title), htmlEscaper.Replace(show.Hosts[0].Name), htmlEscaper.Replace(show.Hosts[1].Name),
		minutes, htmlEscaper.Replace(url))
}

// htmlEscaper covers what Telegram's HTML parse mode needs, plus the quote
// that would end the href attribute.
var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
