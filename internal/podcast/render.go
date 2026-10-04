package podcast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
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

// Speaker synthesizes one chunk of text in a voice. *tts.Client implements
// it.
type Speaker interface {
	SpeakAs(ctx context.Context, text string, voice tts.Voice) (tts.Speech, error)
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
	qa       QAProfile
	logger   *slog.Logger
	ttsSlots int
	sttSlots int
	maxRunes int
	// respell rewrites the text of each TTS request (WithRespell).
	respell func(string) string
}

// RendererOption tunes a Renderer.
type RendererOption func(*Renderer)

// WithTranscriber turns on whisper QA of every chunk. Without it the renderer
// relies on the token and audio checks alone, which miss mumbled or
// non-speech renders.
func WithTranscriber(t Transcriber) RendererOption {
	return func(r *Renderer) { r.ear = t }
}

// WithQAProfile sets the TTS model's per-take thresholds (QAProfileFor).
// The default is the Russian model's.
func WithQAProfile(p QAProfile) RendererOption {
	return func(r *Renderer) { r.qa = p }
}

// WithRespell rewrites the text of every TTS request with fn, for words the
// model reads wrong as written (RespellForRussianTTS for the Russian model).
// Only the request: whisper is checked against the script's own spelling,
// which is also what the logs and the drop records show.
func WithRespell(fn func(string) string) RendererOption {
	return func(r *Renderer) {
		if fn != nil {
			r.respell = fn
		}
	}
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
		qa:       qaRussian,
		logger:   logger,
		ttsSlots: defaultTTSSlots,
		sttSlots: defaultSTTSlots,
		maxRunes: ChunkMaxRunes,
		respell:  func(s string) string { return s },
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// QA is the TTS profile the renderer checks takes by.
func (r *Renderer) QA() QAProfile { return r.qa }

// RequestText is the text a TTS request for text carries (WithRespell).
func (r *Renderer) RequestText(text string) string { return r.respell(text) }

// voiceLister is the TTS service's cheap health check; *tts.Client
// implements it (GET /audio/voices).
type voiceLister interface {
	Voices(ctx context.Context) ([]string, error)
}

// Preflight checks that the TTS service is up and offers both hosts' voices.
// Produce runs it before writing the script, which costs ~2 minutes and ~15
// LLM calls that a TTS pod still cold-starting (~6 min) would waste on every
// worker attempt. An unreachable service wraps tts.ErrUnavailable. A voice
// the server does not list is a configuration error the render would only
// meet as a 400 on every chunk; names match case-insensitively, as the server
// accepts «Vivian» for «vivian». A reference voice travels in the request and
// is never listed, so it is not looked up (the list is still fetched, as the
// health check). Any other failure of the voices endpoint (a 404, an odd body)
// is logged and let through: a quirk of that endpoint must not block every
// episode. A Speaker with no voices list always passes.
func (r *Renderer) Preflight(ctx context.Context) error {
	vl, ok := r.speaker.(voiceLister)
	if !ok {
		return nil
	}
	voices, err := vl.Voices(ctx)
	if err != nil {
		if errors.Is(err, tts.ErrUnavailable) || ctx.Err() != nil {
			return fmt.Errorf("tts preflight: %w", err)
		}
		r.logger.Warn("podcast: tts voices check failed, going on without it", "err", err)
		return nil
	}
	if len(voices) == 0 {
		r.logger.Warn("podcast: tts lists no voices, going on without the voice check")
		return nil
	}
	for _, h := range r.show.Hosts {
		if h.Voice.Ref != nil {
			continue
		}
		if !slices.ContainsFunc(voices, func(v string) bool { return strings.EqualFold(v, h.Voice.Name) }) {
			return fmt.Errorf("tts preflight: voice %q of host %s is not offered by the TTS server (it has %s)",
				h.Voice.Name, h.Name, strings.Join(voices, ", "))
		}
	}
	return nil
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
	// TailNearMiss counts kept takes that passed the tail check although
	// whisper missed one of their last content words (hearing.nearMiss):
	// mostly whisper skipping a word, now and then a lost last word the
	// checks could not prove. Each one is logged at Info.
	TailNearMiss int
	Speech       time.Duration
	Duration     time.Duration
	Elapsed      time.Duration
	// ChunkQA is what the checks found on each piece of text, in script
	// order. The dry run reports it; the production log line leaves it out.
	ChunkQA []ChunkQA `json:",omitempty"`
}

// ChunkQA is the QA record of one piece of text: a chunk, or one sentence
// piece of a re-split chunk. It describes the take kept, or the failed takes
// of text that was dropped, so a render can be audited without transcribing
// it again.
type ChunkQA struct {
	Chunk     int      `json:"chunk"`           // chunk index in script order, from 0
	Piece     int      `json:"piece,omitempty"` // sentence piece of a re-split chunk, from 1; 0 = the whole chunk
	Voice     string   `json:"voice"`
	Runes     int      `json:"runes"`
	Kept      string   `json:"kept"`              // ok, least_bad, whole or dropped (the kept* constants)
	Takes     int      `json:"takes"`             // takes synthesized of this text
	Reasons   []string `json:"reasons,omitempty"` // checks the kept take failed; for dropped text, every failed take's
	PitchHz   float64  `json:"pitchHz,omitempty"` // median F0 of the kept take (audio.MedianPitch)
	Checked   bool     `json:"checked"`           // whisper heard the kept take
	Recall    float64  `json:"recall"`            // -1 when not checked
	Missed    int      `json:"missed"`            // content words whisper did not hear
	TailHeard int      `json:"tailHeard"`         // of the last tailWords content words, heard
	TailTotal int      `json:"tailTotal"`
	LastHeard bool     `json:"lastHeard"` // the last content word was heard
	NearMiss  bool     `json:"nearMiss,omitempty"`
	Text      string   `json:"text"`
	Heard     string   `json:"heard,omitempty"` // whisper's transcript of the kept take
}

// How a piece of text ended up in the episode (ChunkQA.Kept).
const (
	keptOK       = "ok"        // a take passed every check
	keptLeastBad = "least_bad" // every take failed a check; the least-bad one was kept
	keptWhole    = "whole"     // a re-split lost a sentence; the chunk's least-bad whole take was kept instead
	keptDropped  = "dropped"   // no take was usable: the text is not in the episode
)

// Render synthesizes the script and returns mono 16-bit PCM at its sample
// rate.
func (r *Renderer) Render(ctx context.Context, s Script) (pcm []int16, sampleRate int, err error) {
	pcm, sampleRate, _, err = r.RenderWithStats(ctx, s)
	return pcm, sampleRate, err
}

// errTooManyDrops and errNothingToSay are the render failures the script
// itself causes: a new script may render where this one could not, while
// rendering it again would fail the same way (see scriptAtFault).
var (
	errTooManyDrops = errors.New("too many chunks dropped")
	errNothingToSay = errors.New("render: the script has nothing to say")
)

// scriptAtFault reports whether a render error lies with the script rather
// than with the services (the TTS down, the job out of time).
func scriptAtFault(err error) bool {
	return errors.Is(err, errTooManyDrops) || errors.Is(err, errNothingToSay)
}

// RenderWithStats is Render plus what happened on the way.
//
// Chunks are synthesized concurrently (4 TTS and 2 whisper requests at most)
// and assembled in script order. A chunk is tried up to three times and the
// first candidate that passes every check is kept; if none does, a chunk of
// several sentences is re-rendered sentence by sentence (see resplit), and a
// single sentence falls back to its least-bad candidate if it is still
// intelligible, else it is dropped. The render fails when more than 5% of the
// chunks lost text, or at once when the TTS service is unavailable (the
// worker retries the whole job later — a cold-starting pod outlasts any
// per-chunk retry). Whisper failures never fail the render; they only skip
// QA.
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
	slices.SortFunc(st.ChunkQA, func(a, b ChunkQA) int {
		return cmp.Or(cmp.Compare(a.Chunk, b.Chunk), cmp.Compare(a.Piece, b.Piece))
	})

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
		"tail_near_miss", st.TailNearMiss, "whisper_checked", st.Transcribed, "whisper_skipped", st.WhisperSkipped, "whisper_off", st.WhisperOff,
		"speech", st.Speech.Round(time.Second), "duration", st.Duration.Round(time.Second),
		"elapsed", st.Elapsed.Round(time.Millisecond))
	return pcm, tts.SampleRate, st, nil
}

// chunkJob is one TTS chunk in script order.
type chunkJob struct {
	index int // in script order, from 0
	seg   int // segment index: a new segment means a section break
	host  int
	voice tts.Voice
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
			if voice.Name == "" && voice.Ref == nil {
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
				jobs = append(jobs, chunkJob{index: len(jobs), seg: si, host: t.Host, voice: voice, text: p})
			}
			if !said {
				r.logger.Warn("podcast: turn has nothing to say after cleanup, skipped", "turn", turns, "text", clip(t.Text, 80))
			}
		}
	}
	if len(jobs) == 0 {
		return nil, turns, errNothingToSay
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
	final    bool    // retrying the same text is pointless: the server rejected the request, or the context ran out
	recall   float64 // -1 when whisper did not check this take
	pitchHz  float64 // median F0 of the trimmed take, 0 when not measured

	// What whisper heard, when it checked the take (checked).
	checked    bool
	heard      hearing
	transcript string
}

func (c candidate) ok() bool { return len(c.reasons) == 0 }

// lostTail: whisper did not hear the take's last words, so its end is
// probably missing.
func (c candidate) lostTail() bool { return slices.Contains(c.reasons, reasonTail) }

// offVoice: the take's pitch left its voice's band.
func (c candidate) offVoice() bool { return slices.Contains(c.reasons, reasonVoice) }

// acceptable says whether a failed take may still be kept as a last resort:
// its audio is complete and, if whisper heard it, mostly intelligible.
func (c candidate) acceptable() bool {
	return !c.unusable && (c.recall < 0 || c.recall >= acceptRecall)
}

// renderChunk renders one chunk into one or more levelled pieces (several
// when it had to be re-split), or none when it was dropped.
func (rn *renderRun) renderChunk(ctx context.Context, job chunkJob) ([][]int16, error) {
	good, whole, err := rn.synthesize(ctx, job.text, job.voice, chunkAttempts)
	if err != nil {
		return nil, err
	}
	if good != nil {
		rn.record(job, 0, job.text, keptOK, *good, len(whole)+1)
		return [][]int16{level(good.pcm)}, nil
	}
	if pieces := resplitPieces(job.text, rn.r.maxRunes); len(pieces) > 1 {
		return rn.resplit(ctx, job, pieces, whole)
	}
	pcm := rn.lastResort(job, job.text, whole)
	if pcm == nil {
		return nil, rn.dropChunk()
	}
	return [][]int16{level(pcm)}, nil
}

// resplitPieces cuts a chunk that failed every attempt into its sentences,
// merging a sentence under chunkMinRunes into a neighbour the way Chunks
// does: a lone «Да.» or «Хм.» is the input the model drawls or runs away on,
// and under 40 runes neither the slow check nor the recall check can catch
// it. When merging would leave a single piece («Да.» plus one long sentence),
// the plain sentences are kept instead, so the long sentence still gets its
// own fresh attempts rather than going straight to the least-bad whole take.
// On the 2026-09-29 script, 31 of the 53 chunks of several sentences hold one
// under 40 runes; merging keeps it from going out alone in 16 of them, and
// the other 15 are the «Да.» plus one sentence shape.
func resplitPieces(text string, maxRunes int) []string {
	sents := Sentences(text)
	// mergeShortChunks edits its argument in place.
	if merged := mergeShortChunks(slices.Clone(sents), maxRunes); len(merged) > 1 {
		return merged
	}
	return sents
}

// resplitPiece is one re-rendered piece of a chunk.
type resplitPiece struct {
	text     string
	pcm      []int16   // nil when the piece was lost
	leastBad bool      // kept as a last resort
	take     candidate // the take kept
	failed   []candidate
}

// resplit re-renders a chunk that failed every attempt piece by piece, each
// with sentenceAttempts and the least-bad fallback. If a piece is still lost,
// the chunk's own least-bad whole take is kept instead when it is acceptable
// and at least as complete as what the pieces saved (whisper's recall against
// the share of runes kept; any complete take when whisper did not hear it):
// a whole take rejected only for a lead-in hum beats cutting a sentence out
// of the dialogue and spending a unit of the drop budget. Only the outcome
// kept is counted.
func (rn *renderRun) resplit(ctx context.Context, job chunkJob, texts []string, whole []candidate) ([][]int16, error) {
	rn.update(func(s *RenderStats) { s.Resplit++ })
	rn.r.logger.Info("podcast: chunk failed every attempt, re-rendering it sentence by sentence",
		"pieces", len(texts), "reasons", reasonsOf(whole), "text", clip(job.text, 80))

	pieces := make([]resplitPiece, 0, len(texts))
	keptRunes, allRunes, lost := 0, 0, false
	for _, text := range texts {
		good, failed, err := rn.synthesize(ctx, text, job.voice, sentenceAttempts)
		if err != nil {
			return nil, err
		}
		p := resplitPiece{text: text, failed: failed}
		if good != nil {
			p.pcm, p.take = good.pcm, *good
		} else if best, ok := bestAcceptable(failed); ok {
			p.pcm, p.leastBad, p.take = best.pcm, true, best
		}
		n := utf8.RuneCountInString(text)
		allRunes += n
		if p.pcm != nil {
			keptRunes += n
		} else {
			lost = true
		}
		pieces = append(pieces, p)
	}

	if lost {
		// A whole take that lost its end is no better than the pieces: its
		// recall can look fine while the last sentence is missing.
		saved := float64(keptRunes) / float64(max(allRunes, 1))
		complete := slices.DeleteFunc(slices.Clone(whole), candidate.lostTail)
		if best, ok := bestAcceptable(complete); ok && (best.recall < 0 || best.recall >= saved) {
			rn.keptLeastBad("podcast: a sentence could not be rendered, kept the least-bad whole take instead",
				job.text, best)
			rn.record(job, 0, job.text, keptWhole, best, len(whole))
			return [][]int16{level(best.pcm)}, nil
		}
	}

	out := make([][]int16, 0, len(pieces))
	for i, p := range pieces {
		takes := len(p.failed) + btoi(!p.leastBad && p.pcm != nil)
		switch {
		case p.pcm == nil:
			rn.dropped(p.text, p.failed)
			rn.recordDropped(job, i+1, p.text, p.failed)
			continue
		case p.leastBad:
			rn.keptLeastBad("podcast: kept the least-bad take", p.text, p.take)
			rn.record(job, i+1, p.text, keptLeastBad, p.take, takes)
		default:
			rn.record(job, i+1, p.text, keptOK, p.take, takes)
		}
		out = append(out, level(p.pcm))
	}
	if lost {
		if err := rn.dropChunk(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// synthesize tries text up to attempts times and returns the first take that
// passes every check (nil if none did) and the takes that failed before it.
// err is set only for failures that end the render: the TTS service is down,
// or ctx is done.
func (rn *renderRun) synthesize(ctx context.Context, text string, voice tts.Voice, attempts int) (*candidate, []candidate, error) {
	var failed []candidate
	for range attempts {
		c, err := rn.attempt(ctx, text, voice)
		if err != nil {
			return nil, nil, err
		}
		if c.ok() {
			return &c, failed, nil
		}
		rn.update(func(s *RenderStats) {
			s.Retries++
			for _, reason := range c.reasons {
				s.Rejected[reason]++
			}
		})
		rn.r.logger.Debug("podcast: take rejected", "reasons", c.reasons, "recall", c.recall,
			"pitch_hz", math.Round(c.pitchHz), "audio", c.dur.Round(10*time.Millisecond), "text", clip(text, 60))
		failed = append(failed, c)
		if c.final {
			break
		}
	}
	return nil, failed, nil
}

// attempt synthesizes one take and runs every check on it.
func (rn *renderRun) attempt(ctx context.Context, text string, voice tts.Voice) (candidate, error) {
	qa := rn.r.qa
	runes := utf8.RuneCountInString(text)
	sp, err := rn.speak(ctx, text, voice)
	if err != nil {
		if errors.Is(err, tts.ErrUnavailable) || ctx.Err() != nil {
			return candidate{}, err
		}
		// The Russian model ran out of tokens and sent no audio. A take that
		// hit max_new_tokens was a runaway and another may not be; one that
		// filled the context will fill it again.
		var cut *tts.TruncatedError
		if errors.As(err, &cut) {
			rn.r.logger.Warn("podcast: tts generation cut off", "generated", cut.Generated, "budget", cut.Budget,
				"context_full", cut.ContextFull(), "runes", runes, "text", clip(text, 60))
			return candidate{reasons: []string{reasonTruncated}, unusable: true, final: cut.ContextFull(), recall: -1}, nil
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
	if qa.runaway(sp.OutputTokens, runes) {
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
	if rate > qa.maxRunesPerSec {
		c.reasons = append(c.reasons, reasonFast)
	}
	if audio.LongestSilence(c.pcm, tts.SampleRate) > maxStall {
		c.reasons = append(c.reasons, reasonStall)
	}
	// Under rateCheckMinRunes a take's pitch says little about the voice: a
	// lone «Точно!» or «Хм.» of the male voice reaches 204–214 Hz.
	c.pitchHz, _ = audio.MedianPitch(c.pcm, tts.SampleRate)
	if b, ok := qa.voiceBand(voice); ok && runes >= rateCheckMinRunes && b.outside(c.pitchHz) {
		c.reasons = append(c.reasons, reasonVoice)
	}
	// Whisper hears every complete take, failed or not: its recall ranks the
	// takes if none passes.
	if err := rn.listen(ctx, text, &c); err != nil {
		return candidate{}, err
	}
	return c, nil
}

func (rn *renderRun) speak(ctx context.Context, text string, voice tts.Voice) (tts.Speech, error) {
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
	return rn.r.speaker.SpeakAs(ctx, rn.r.RequestText(text), voice)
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

	qa := rn.r.qa
	h := hear(text, tr.Text, qa.skipBrandWords)
	c.checked, c.heard, c.transcript = true, h, tr.Text
	c.recall = h.recall()
	if c.recall < minRecall && h.missed() >= qa.minRecallMisses {
		c.reasons = append(c.reasons, reasonRecall)
	}
	if qa.tailCheck && h.tailLost() {
		c.reasons = append(c.reasons, reasonTail)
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

// lastResort keeps the least-bad take of a chunk if one is acceptable, else
// drops the text (returns nil), and counts and records either outcome.
func (rn *renderRun) lastResort(job chunkJob, text string, failed []candidate) []int16 {
	best, ok := bestAcceptable(failed)
	if !ok {
		rn.dropped(text, failed)
		rn.recordDropped(job, 0, text, failed)
		return nil
	}
	rn.keptLeastBad("podcast: kept the least-bad take", text, best)
	rn.record(job, 0, text, keptLeastBad, best, len(failed))
	return best.pcm
}

// bestAcceptable picks the least-bad acceptable take: one that kept its end
// (a take that lost its last words would drop the end of the text without a
// trace in the stats), then one in its voice's pitch band (a drifted voice is
// heard, but the text is all there), then the best recall, then the fewest
// failed checks, then the shortest (drawn-out takes are longer). It only
// picks; the caller counts what it keeps or drops.
func bestAcceptable(failed []candidate) (candidate, bool) {
	var keep []candidate
	for _, c := range failed {
		if c.acceptable() {
			keep = append(keep, c)
		}
	}
	if len(keep) == 0 {
		return candidate{}, false
	}
	return slices.MinFunc(keep, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(btoi(a.lostTail()), btoi(b.lostTail())),
			cmp.Compare(btoi(a.offVoice()), btoi(b.offVoice())),
			cmp.Compare(b.recall, a.recall),
			cmp.Compare(len(a.reasons), len(b.reasons)),
			cmp.Compare(a.dur, b.dur),
		)
	}), true
}

// keptLeastBad counts and logs a take kept although it failed a check.
func (rn *renderRun) keptLeastBad(msg, text string, c candidate) {
	rn.update(func(s *RenderStats) { s.LeastBad++ })
	rn.r.logger.Info(msg, "reasons", c.reasons, "recall", c.recall, "pitch_hz", math.Round(c.pitchHz),
		"audio", c.dur.Round(10*time.Millisecond), "text", clip(text, 80))
}

// record files the QA record of a kept take of text (a whole chunk, or its
// sentence piece piece) and counts and logs it if whisper missed a word at
// its end although it passed the tail check.
func (rn *renderRun) record(job chunkJob, piece int, text, kept string, c candidate, takes int) {
	q := ChunkQA{
		Chunk: job.index, Piece: piece, Voice: job.voice.Name, Runes: utf8.RuneCountInString(text),
		Kept: kept, Takes: takes, Reasons: c.reasons, PitchHz: math.Round(c.pitchHz*10) / 10,
		Checked: c.checked, Recall: c.recall, Text: text, Heard: c.transcript,
	}
	if c.checked {
		h := c.heard
		q.Missed, q.TailHeard, q.TailTotal, q.LastHeard = h.missed(), h.tailHeard, h.tail, h.lastHeard
		q.NearMiss = h.nearMiss()
	}
	rn.update(func(s *RenderStats) {
		s.ChunkQA = append(s.ChunkQA, q)
		if q.NearMiss {
			s.TailNearMiss++
		}
	})
	if q.NearMiss {
		rn.r.logger.Info("podcast: take kept although whisper missed a word at its end",
			"chunk", job.index, "kept", kept, "recall", c.recall, "tail_heard", q.TailHeard, "tail", q.TailTotal,
			"last_heard", q.LastHeard, "text_end", clipEnd(text, 60), "heard_end", clipEnd(c.transcript, 60))
	}
}

// recordDropped files the QA record of text no take could carry.
func (rn *renderRun) recordDropped(job chunkJob, piece int, text string, failed []candidate) {
	var reasons []string
	for _, c := range failed {
		for _, r := range c.reasons {
			if !slices.Contains(reasons, r) {
				reasons = append(reasons, r)
			}
		}
	}
	q := ChunkQA{
		Chunk: job.index, Piece: piece, Voice: job.voice.Name, Runes: utf8.RuneCountInString(text),
		Kept: keptDropped, Takes: len(failed), Reasons: reasons, Recall: -1, Text: text,
	}
	rn.update(func(s *RenderStats) { s.ChunkQA = append(s.ChunkQA, q) })
}

// dropped counts and logs text that no take could carry.
func (rn *renderRun) dropped(text string, failed []candidate) {
	runes := utf8.RuneCountInString(text)
	rn.update(func(s *RenderStats) {
		s.DroppedPieces++
		s.DroppedRunes += runes
	})
	rn.r.logger.Warn("podcast: text dropped, no take was usable",
		"reasons", reasonsOf(failed), "runes", runes, "text", clip(text, 120))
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

// clipEnd keeps the last n runes of s, for a log line about its end.
func clipEnd(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
