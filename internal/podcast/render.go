package podcast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"hackernews-summarizator/internal/audio"
	"hackernews-summarizator/internal/stt"
	"hackernews-summarizator/internal/tts"
)

// Speaker synthesizes one chunk of text. *tts.Client implements it.
type Speaker interface {
	Speak(ctx context.Context, text, voice string) (tts.Speech, error)
}

// Transcriber is the renderer's QA ear. *stt.Client implements it.
type Transcriber interface {
	Transcribe(ctx context.Context, pcm []int16, sampleRate int, prompt string) (stt.Transcript, error)
}

// Measured rendering and assembly parameters (r3-mechanics).
const (
	// defaultTTSSlots: the GPU is shared; 4 concurrent requests synthesize a
	// 12k-rune episode in 43–47 s and more buy nothing.
	defaultTTSSlots = 4
	defaultSTTSlots = 2

	// chunkAttempts / sentenceAttempts: generation is stochastic (token count
	// CV ~10%) and no sentence failed in all 4 takes of 1152 renders, so a
	// couple of retries fix almost everything.
	chunkAttempts    = 3
	sentenceAttempts = 2

	// maxDropShare: losing more than this of an episode's text is no longer
	// a podcast of the digest; fail and let the worker retry later.
	maxDropShare = 0.05

	// earDownAfter: whisper transport failures after which QA is switched off
	// for the rest of the render. Each one already cost the stt client two
	// attempts; a whisper outage must not multiply that by every chunk.
	earDownAfter = 3

	// Speech-to-speech gaps. The same speaker's next chunk matches the model's
	// own pause between sentences (450–575 ms); a speaker change is a little
	// longer, a section break clearly longer.
	gapSameMs    = 450
	gapChangeMs  = 550
	gapSectionMs = 1200
	// keptMarginMs is what audio.TrimSilence leaves around the speech (40 ms
	// before, 100 ms after); the inserted silence is the gap minus it.
	keptMarginMs = 140
	// leadInMs / tailOutMs pad the episode so a player's first frames and the
	// MP3 encoder's padding never eat the first or last syllable.
	leadInMs  = 300
	tailOutMs = 700
)

// Renderer turns a Script into one mono PCM stream: every turn cleaned for
// speech and chunked, each chunk synthesized, checked, trimmed and levelled,
// the chunks joined with measured pauses.
type Renderer struct {
	speaker  Speaker
	ear      Transcriber // nil = QA by whisper off
	show     Show
	logger   *slog.Logger
	ttsSlots int
	sttSlots int
	maxRunes int
}

// RendererOption tunes a Renderer.
type RendererOption func(*Renderer)

// WithTranscriber turns on whisper QA of every chunk. Without it the renderer
// relies on the token and audio checks alone, which miss mumbled or
// non-speech renders.
func WithTranscriber(t Transcriber) RendererOption {
	return func(r *Renderer) { r.ear = t }
}

// WithConcurrency overrides the number of concurrent TTS and whisper
// requests (defaults 4 and 2, the shared GPUs' measured limits).
func WithConcurrency(ttsSlots, sttSlots int) RendererOption {
	return func(r *Renderer) {
		if ttsSlots > 0 {
			r.ttsSlots = ttsSlots
		}
		if sttSlots > 0 {
			r.sttSlots = sttSlots
		}
	}
}

// NewRenderer builds a renderer speaking with the show's voices.
func NewRenderer(sp Speaker, show Show, logger *slog.Logger, opts ...RendererOption) *Renderer {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Renderer{
		speaker:  sp,
		show:     show,
		logger:   logger,
		ttsSlots: defaultTTSSlots,
		sttSlots: defaultSTTSlots,
		maxRunes: ChunkMaxRunes,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// RenderStats describes one render, for the per-podcast log line.
type RenderStats struct {
	Turns          int
	Chunks         int            // TTS chunks planned
	Runes          int            // runes in those chunks
	Requests       int            // Speak calls, retries included
	Retries        int            // takes rejected by a check (each one led to another take or a fallback)
	Rejected       map[string]int // rejected takes by reason (a take can fail several checks)
	Resplit        int            // chunks re-rendered sentence by sentence
	LeastBad       int            // pieces kept although every candidate failed a check
	DroppedChunks  int            // chunks that lost some or all of their text
	DroppedPieces  int            // chunks or sentences dropped
	DroppedRunes   int
	Transcribed    int  // whisper checks made
	WhisperSkipped int  // candidates left unchecked because whisper failed
	WhisperOff     bool // whisper was switched off mid-render after repeated failures
	Speech         time.Duration
	Duration       time.Duration
	Elapsed        time.Duration
}

// Render synthesizes the script and returns mono 16-bit PCM at its sample
// rate.
func (r *Renderer) Render(ctx context.Context, s Script) (pcm []int16, sampleRate int, err error) {
	pcm, sampleRate, _, err = r.RenderWithStats(ctx, s)
	return pcm, sampleRate, err
}

// errTooManyDrops ends a render whose drop budget is spent.
var errTooManyDrops = errors.New("too many chunks dropped")

// RenderWithStats is Render plus what happened on the way.
//
// Chunks are synthesized concurrently (4 TTS and 2 whisper requests at most)
// and assembled in script order. A chunk is tried up to three times and the
// first candidate that passes every check is kept; if none does, a chunk of
// several sentences is re-rendered sentence by sentence, and a single
// sentence falls back to its least-bad candidate if it is still intelligible,
// else it is dropped. The render fails when more than 5% of the chunks lost
// text, or at once when the TTS service is unavailable (the worker retries
// the whole job later — a cold-starting pod outlasts any per-chunk retry).
// Whisper failures never fail the render; they only skip QA.
func (r *Renderer) RenderWithStats(ctx context.Context, s Script) ([]int16, int, RenderStats, error) {
	start := time.Now()
	jobs, turns, err := r.plan(s)
	st := RenderStats{Turns: turns, Chunks: len(jobs), Rejected: map[string]int{}}
	for _, j := range jobs {
		st.Runes += utf8.RuneCountInString(j.text)
	}
	if err != nil {
		return nil, 0, st, err
	}

	run := &renderRun{
		r:      r,
		tts:    make(chan struct{}, r.ttsSlots),
		stt:    make(chan struct{}, r.sttSlots),
		stats:  st,
		budget: int(maxDropShare * float64(len(jobs))),
	}
	results := make([][][]int16, len(jobs))

	g, gctx := errgroup.WithContext(ctx)
	// Twice the TTS slots: while some chunks wait for whisper, others keep
	// the TTS GPU busy. Jobs start in script order.
	g.SetLimit(2 * r.ttsSlots)
	for i := range jobs {
		g.Go(func() error {
			pieces, err := run.renderChunk(gctx, jobs[i])
			if err != nil {
				return fmt.Errorf("chunk %d/%d: %w", i+1, len(jobs), err)
			}
			results[i] = pieces
			return nil
		})
	}
	err = g.Wait()

	// Every goroutine has returned: the stats are no longer shared.
	st = run.stats
	st.WhisperOff = run.earOff.Load()

	if err != nil {
		st.Elapsed = time.Since(start)
		if errors.Is(err, errTooManyDrops) {
			err = fmt.Errorf("render: %d of %d chunks lost text (limit %d): %w", st.DroppedChunks, st.Chunks, run.budget, err)
		} else {
			err = fmt.Errorf("render: %w", err)
		}
		return nil, 0, st, err
	}

	pcm, speech := assemble(jobs, results)
	st.Speech = speech
	st.Duration = audio.Duration(len(pcm), tts.SampleRate)
	st.Elapsed = time.Since(start)
	if speech == 0 {
		return nil, 0, st, errors.New("render: no chunk produced audio")
	}
	r.logger.Info("podcast: audio rendered",
		"turns", st.Turns, "chunks", st.Chunks, "runes", st.Runes, "requests", st.Requests,
		"retries", st.Retries, "rejected", st.Rejected, "resplit", st.Resplit, "least_bad", st.LeastBad,
		"dropped_chunks", st.DroppedChunks, "dropped_pieces", st.DroppedPieces, "dropped_runes", st.DroppedRunes,
		"whisper_checked", st.Transcribed, "whisper_skipped", st.WhisperSkipped, "whisper_off", st.WhisperOff,
		"speech", st.Speech.Round(time.Second), "duration", st.Duration.Round(time.Second),
		"elapsed", st.Elapsed.Round(time.Millisecond))
	return pcm, tts.SampleRate, st, nil
}

// chunkJob is one TTS chunk in script order.
type chunkJob struct {
	seg   int // segment index: a new segment means a section break
	host  int
	voice string
	text  string
}

// plan cleans every turn for speech and splits it into chunks.
func (r *Renderer) plan(s Script) ([]chunkJob, int, error) {
	var jobs []chunkJob
	turns := 0
	for si, seg := range s.Segments {
		for _, t := range seg.Turns {
			turns++
			if t.Host < 0 || t.Host > 1 {
				return nil, turns, fmt.Errorf("render: turn %d has host %d", turns, t.Host)
			}
			voice := r.show.Hosts[t.Host].Voice
			if voice == "" {
				return nil, turns, fmt.Errorf("render: host %d has no voice", t.Host)
			}
			pieces := Chunks(ForSpeech(t.Text), r.maxRunes)
			said := false
			for _, p := range pieces {
				// A piece without a letter or digit ("…", a leftover "--")
				// has nothing to say, and odd inputs are what makes the
				// model babble.
				if !strings.ContainsFunc(p, func(c rune) bool { return unicode.IsLetter(c) || unicode.IsDigit(c) }) {
					continue
				}
				said = true
				jobs = append(jobs, chunkJob{seg: si, host: t.Host, voice: voice, text: p})
			}
			if !said {
				r.logger.Warn("podcast: turn has nothing to say after cleanup, skipped", "turn", turns, "text", clip(t.Text, 80))
			}
		}
	}
	if len(jobs) == 0 {
		return nil, turns, errors.New("render: the script has nothing to say")
	}
	return jobs, turns, nil
}

// assemble joins the rendered pieces with the measured pauses. The gap
// between two pieces depends on what separates them: a segment boundary, a
// change of speaker, or nothing (the same speaker goes on). A dropped chunk
// leaves no hole: its neighbours are joined directly.
func assemble(jobs []chunkJob, results [][][]int16) (pcm []int16, speech time.Duration) {
	n := 0
	for _, pieces := range results {
		for _, p := range pieces {
			n += len(p) + tts.SampleRate*gapSectionMs/1000
		}
	}
	out := make([]int16, 0, n)
	out = append(out, audio.Silence(tts.SampleRate, leadInMs)...)
	speechSamples := 0
	prev := -1
	for i, pieces := range results {
		for _, p := range pieces {
			if prev >= 0 {
				out = append(out, audio.Silence(tts.SampleRate, gapMs(jobs[prev], jobs[i])-keptMarginMs)...)
			}
			out = append(out, p...)
			speechSamples += len(p)
			prev = i
		}
	}
	out = append(out, audio.Silence(tts.SampleRate, tailOutMs)...)
	return out, audio.Duration(speechSamples, tts.SampleRate)
}

// gapMs is the speech-to-speech pause between two consecutive pieces.
func gapMs(prev, next chunkJob) int {
	switch {
	case prev.seg != next.seg:
		return gapSectionMs
	case prev.host != next.host:
		return gapChangeMs
	default:
		return gapSameMs
	}
}

// renderRun is the shared state of one Render call.
type renderRun struct {
	r   *Renderer
	tts chan struct{} // semaphore
	stt chan struct{} // semaphore

	mu          sync.Mutex
	stats       RenderStats
	earFailures int
	budget      int // chunks that may lose text

	earOff    atomic.Bool
	earWarned atomic.Bool
}

// candidate is one synthesized take of a piece of text.
type candidate struct {
	pcm      []int16 // trimmed, not levelled
	dur      time.Duration
	reasons  []string
	unusable bool    // error, truncated, runaway or no speech: never kept
	final    bool    // the server rejected the request itself: retrying the same text is pointless
	recall   float64 // -1 when whisper did not check this take
}

func (c candidate) ok() bool { return len(c.reasons) == 0 }

// acceptable says whether a failed take may still be kept as a last resort:
// its audio is complete and, if whisper heard it, mostly intelligible.
func (c candidate) acceptable() bool {
	return !c.unusable && (c.recall < 0 || c.recall >= acceptRecall)
}

// renderChunk renders one chunk into one or more levelled pieces (several
// when it had to be re-split), or none when it was dropped.
func (rn *renderRun) renderChunk(ctx context.Context, job chunkJob) ([][]int16, error) {
	pcm, failed, err := rn.synthesize(ctx, job.text, job.voice, chunkAttempts)
	if err != nil {
		return nil, err
	}
	if pcm != nil {
		return [][]int16{level(pcm)}, nil
	}

	if sents := Sentences(job.text); len(sents) > 1 {
		rn.update(func(s *RenderStats) { s.Resplit++ })
		rn.r.logger.Info("podcast: chunk failed every attempt, re-rendering it sentence by sentence",
			"sentences", len(sents), "reasons", reasonsOf(failed), "text", clip(job.text, 80))
		var out [][]int16
		lost := false
		for _, sent := range sents {
			pcm, failed, err := rn.synthesize(ctx, sent, job.voice, sentenceAttempts)
			if err != nil {
				return nil, err
			}
			if pcm == nil {
				pcm = rn.lastResort(sent, failed)
			}
			if pcm == nil {
				lost = true
				continue
			}
			out = append(out, level(pcm))
		}
		if lost {
			if err := rn.dropChunk(); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	if pcm = rn.lastResort(job.text, failed); pcm == nil {
		return nil, rn.dropChunk()
	}
	return [][]int16{level(pcm)}, nil
}

// synthesize tries text up to attempts times and returns the first take that
// passes every check, or all the failed takes. err is set only for failures
// that end the render: the TTS service is down, or ctx is done.
func (rn *renderRun) synthesize(ctx context.Context, text, voice string, attempts int) ([]int16, []candidate, error) {
	var failed []candidate
	for range attempts {
		c, err := rn.attempt(ctx, text, voice)
		if err != nil {
			return nil, nil, err
		}
		if c.ok() {
			return c.pcm, failed, nil
		}
		rn.update(func(s *RenderStats) {
			s.Retries++
			for _, reason := range c.reasons {
				s.Rejected[reason]++
			}
		})
		rn.r.logger.Debug("podcast: take rejected", "reasons", c.reasons, "recall", c.recall,
			"audio", c.dur.Round(10*time.Millisecond), "text", clip(text, 60))
		failed = append(failed, c)
		if c.final {
			break
		}
	}
	return nil, failed, nil
}

// attempt synthesizes one take and runs every check on it.
func (rn *renderRun) attempt(ctx context.Context, text, voice string) (candidate, error) {
	runes := utf8.RuneCountInString(text)
	sp, err := rn.speak(ctx, text, voice)
	if err != nil {
		if errors.Is(err, tts.ErrUnavailable) || ctx.Err() != nil {
			return candidate{}, err
		}
		// The service is up but this request failed: a 4xx is our request's
		// fault and will fail again as is; a malformed body may not.
		var apiErr *tts.APIError
		rn.r.logger.Warn("podcast: tts request failed", "err", err, "text", clip(text, 60))
		return candidate{reasons: []string{reasonError}, unusable: true, final: errors.As(err, &apiErr), recall: -1}, nil
	}

	c := candidate{recall: -1}
	if sp.Truncated() {
		c.reasons = append(c.reasons, reasonTruncated)
		c.unusable = true
	}
	if sp.Runaway(runes) {
		c.reasons = append(c.reasons, reasonRunaway)
		c.unusable = true
	}
	c.pcm = audio.TrimSilence(sp.PCM, tts.SampleRate)
	if len(c.pcm) == 0 {
		c.reasons = append(c.reasons, reasonNoSpeech)
		c.unusable = true
		return c, nil
	}
	c.dur = audio.Duration(len(c.pcm), tts.SampleRate)
	if c.unusable {
		return c, nil
	}

	rate := float64(runes) / c.dur.Seconds()
	if runes >= rateCheckMinRunes && rate < minRunesPerSec {
		c.reasons = append(c.reasons, reasonSlow)
	}
	if rate > maxRunesPerSec {
		c.reasons = append(c.reasons, reasonFast)
	}
	if audio.LongestSilence(c.pcm, tts.SampleRate) > maxStall {
		c.reasons = append(c.reasons, reasonStall)
	}
	// Whisper hears every complete take, failed or not: its recall ranks the
	// takes if none passes.
	if err := rn.listen(ctx, text, &c); err != nil {
		return candidate{}, err
	}
	return c, nil
}

func (rn *renderRun) speak(ctx context.Context, text, voice string) (tts.Speech, error) {
	if err := ctx.Err(); err != nil {
		return tts.Speech{}, err
	}
	select {
	case rn.tts <- struct{}{}:
	case <-ctx.Done():
		return tts.Speech{}, ctx.Err()
	}
	defer func() { <-rn.tts }()
	rn.update(func(s *RenderStats) { s.Requests++ })
	return rn.r.speaker.Speak(ctx, text, voice)
}

// listen runs the whisper checks on c. It only returns ctx's error: whisper
// failures skip QA for this take.
func (rn *renderRun) listen(ctx context.Context, text string, c *candidate) error {
	if rn.r.ear == nil {
		return nil
	}
	if rn.earOff.Load() {
		rn.update(func(s *RenderStats) { s.WhisperSkipped++ })
		return nil
	}
	select {
	case rn.stt <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if rn.earOff.Load() { // switched off while this take waited for a slot
		<-rn.stt
		rn.update(func(s *RenderStats) { s.WhisperSkipped++ })
		return nil
	}
	tr, err := rn.r.ear.Transcribe(ctx, c.pcm, tts.SampleRate, "")
	<-rn.stt
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rn.earFailed(err)
		return nil
	}
	rn.update(func(s *RenderStats) { s.Transcribed++ })

	c.recall = contentRecall(text, tr.Text)
	if c.recall < minRecall {
		c.reasons = append(c.reasons, reasonRecall)
	}
	if len(tr.Words) > 0 {
		if tr.Words[0].Start > maxLeadIn {
			c.reasons = append(c.reasons, reasonLateStart)
		}
		if c.dur.Seconds()-tr.Words[len(tr.Words)-1].End > maxTailOut {
			c.reasons = append(c.reasons, reasonEarlyEnd)
		}
	}
	return nil
}

// earFailed records a whisper failure: QA is skipped for the take, and after
// repeated transport failures for the rest of the render.
func (rn *renderRun) earFailed(err error) {
	rn.mu.Lock()
	rn.stats.WhisperSkipped++
	down := false
	if errors.Is(err, stt.ErrUnavailable) {
		rn.earFailures++
		down = rn.earFailures >= earDownAfter
	}
	rn.mu.Unlock()

	if !rn.earWarned.Swap(true) {
		rn.r.logger.Warn("podcast: whisper check failed, chunk kept without QA (further failures are only counted)", "err", err)
	}
	if down && !rn.earOff.Swap(true) {
		rn.r.logger.Warn("podcast: whisper unavailable, QA switched off for the rest of the render",
			"failures", earDownAfter, "err", err)
	}
}

// lastResort keeps the least-bad complete take of text if it is acceptable,
// else drops the text (returns nil). Least bad: the best recall, then the
// fewest failed checks, then the shortest (drawn-out takes are longer).
func (rn *renderRun) lastResort(text string, failed []candidate) []int16 {
	var keep []candidate
	for _, c := range failed {
		if c.acceptable() {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		runes := utf8.RuneCountInString(text)
		rn.update(func(s *RenderStats) {
			s.DroppedPieces++
			s.DroppedRunes += runes
		})
		rn.r.logger.Warn("podcast: text dropped, no take was usable",
			"reasons", reasonsOf(failed), "runes", runes, "text", clip(text, 120))
		return nil
	}
	best := slices.MinFunc(keep, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(b.recall, a.recall),
			cmp.Compare(len(a.reasons), len(b.reasons)),
			cmp.Compare(a.dur, b.dur),
		)
	})
	rn.update(func(s *RenderStats) { s.LeastBad++ })
	rn.r.logger.Info("podcast: kept the least-bad take", "reasons", best.reasons, "recall", best.recall,
		"audio", best.dur.Round(10*time.Millisecond), "text", clip(text, 80))
	return best.pcm
}

// dropChunk counts a chunk that lost text and ends the render once the
// budget is spent, instead of rendering the rest of a doomed episode.
func (rn *renderRun) dropChunk() error {
	rn.mu.Lock()
	defer rn.mu.Unlock()
	rn.stats.DroppedChunks++
	if rn.stats.DroppedChunks > rn.budget {
		return errTooManyDrops
	}
	return nil
}

func (rn *renderRun) update(fn func(*RenderStats)) {
	rn.mu.Lock()
	fn(&rn.stats)
	rn.mu.Unlock()
}

// level brings a trimmed chunk to the common speech level: the voices differ
// by up to 12 LU, and the final loudnorm alone leaves 6–13 LU jumps.
func level(pcm []int16) []int16 {
	return audio.Level(pcm, audio.LevelTargetDBFS, audio.LevelPeakCeilingDBFS)
}

func reasonsOf(cs []candidate) [][]string {
	out := make([][]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.reasons)
	}
	return out
}

// clip shortens text for a log line.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
