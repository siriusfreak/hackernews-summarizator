package podcast

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
)

// Writer turns a digest article into a dialogue script.
//
// Why one call per part of the article, in order: single-call scripts varied
// from 8.2k to 14.5k characters over four runs, collapsed into interview
// ping-pong or the article read in two voices, and compressed later sections;
// per-part calls gave 9.0–12.6k characters over 14 episodes with natural
// bridges. The judge is a SEPARATE model: prompting alone does not stop a
// writer from inventing specifics, and the project never publishes invented
// facts.
type Writer struct {
	llm      adkmodel.LLM // writer; built with reasoning_effort "none"
	judge    adkmodel.LLM // fact checker; nil disables the judge pass
	show     Show
	language string
	logger   *slog.Logger
	loc      *time.Location
	framing  Framing
}

// WriterOption tunes a Writer.
type WriterOption func(*Writer)

// WithLocation sets the time zone that decides morning vs evening and the
// date in the episode label (the digest's DIGEST_TZ). Default Europe/Berlin.
func WithLocation(loc *time.Location) WriterOption {
	return func(w *Writer) {
		if loc != nil {
			w.loc = loc
		}
	}
}

// WithFraming replaces the daily-review wording (label, sign-off). A deep
// dive (Digest.Kind DigestStory) always takes StoryFraming.
func WithFraming(f Framing) WriterOption {
	return func(w *Writer) { w.framing = f }
}

// framingFor is the wording of d's episode, chosen by its kind.
func (w *Writer) framingFor(d domain.Digest) Framing {
	switch d.Kind {
	case domain.DigestStory:
		return StoryFraming
	case domain.DigestReport:
		return ReportFraming
	}
	return w.framing
}

// defaultEpisodeZone is where the digest schedule lives; see config DIGEST_TZ.
const defaultEpisodeZone = "Europe/Berlin"

// NewWriter wires the script writer. llm writes and rewrites lines and must be
// built with reasoning effort "none": with "low" 3 of 65 calls burned the
// whole budget on hidden reasoning and returned nothing, and median latency
// was 51 s vs 14 s. judge fact-checks and keeps the global effort. language is
// the article's language; the prompts and speech rules are measured for
// Russian.
func NewWriter(llm, judge adkmodel.LLM, show Show, language string, logger *slog.Logger, opts ...WriterOption) *Writer {
	if logger == nil {
		logger = slog.Default()
	}
	w := &Writer{
		llm:      llm,
		judge:    judge,
		show:     show,
		language: language,
		logger:   logger,
		framing:  DailyFraming,
	}
	for _, o := range opts {
		o(w)
	}
	if w.loc == nil {
		loc, err := time.LoadLocation(defaultEpisodeZone)
		if err != nil {
			logger.Warn("podcast: time zone unavailable, episode labels use UTC", "tz", defaultEpisodeZone, "err", err)
			loc = time.UTC
		}
		w.loc = loc
	}
	if l := strings.ToLower(strings.TrimSpace(language)); l != "" && l != "russian" && l != "ru" && l != "русский" {
		logger.Warn("podcast: the script prompts are written and measured for Russian", "language", language)
	}
	return w
}

// WriteStats describes one Write run, for logs and dry runs.
type WriteStats struct {
	WriterCalls     int // the glossary call, segment calls including regenerations, fix calls
	GlossaryItems   int // Latin names of the article sent to the glossary call
	GlossaryKept    int // spoken forms kept by the glossary filter
	Regenerated     int // segments regenerated once (too few turns, missing host, unknown label, cut off, too long)
	CutOffTrimmed   int // cut-off last turns dropped after the retry
	BrandsReplaced  int // dictionary and glossary names and acronym versions («GPT шесть») transcribed in the script
	GateTurns       int // turns failing a hard gate before the fix pass
	JudgeFlags      int // judge flags kept by the structural filter
	JudgeDropped    int // judge flags dropped by it
	JudgeUnchecked  int // segments whose verdict failed twice: not checked, never "clean"
	FixLines        int // lines sent to the fixer (round 1)
	FixApplied      int
	FixRejected     int // rewrites refused by the acceptance guards
	FixMissing      int // requested lines the fixer did not return
	SentenceDrops   int // unsupported facts removed by deleting their sentence
	TurnsDropped    int // turns that were nothing but an unsupported fact
	OpenersTrimmed  int
	QuestionsMarked int
	GoodbyesLonger  int // bare «Пока, Олег.» extended with the farewell before the gates
	FarewellsFixed  int // invented next-episode times in the sign-off replaced
	ThanksDeduped   int // a second «спасибо, что слушали» removed from the sign-off
	GenderFixed     int // turns where a host spoke of herself or himself in the wrong gender
	ResidualHard    int // turns still failing a hard gate at the end (kept, logged)
	Turns           int
	Runes           int
	Elapsed         time.Duration
}

// Write turns a stored digest into a dialogue script: opening, one segment per
// "## " section, closing.
func (w *Writer) Write(ctx context.Context, d domain.Digest) (Script, error) {
	s, _, err := w.WriteWithStats(ctx, d)
	return s, err
}

// EpisodeLabel is the spoken name of the episode for d («вечерний выпуск,
// двадцать девятое сентября»), the same one the script's greeting uses.
func (w *Writer) EpisodeLabel(d domain.Digest) string {
	return w.framingFor(d).EpisodeLabel(episodeInstant(d), w.loc)
}

// episodeInstant is when the episode "happens": the digest's publication, else
// the end of its window.
func episodeInstant(d domain.Digest) time.Time {
	switch {
	case !d.PublishedAt.IsZero():
		return d.PublishedAt
	case !d.PeriodEnd.IsZero():
		return d.PeriodEnd
	}
	return time.Now()
}

// previousTurnsN is how much of the conversation each section call sees: the
// tail of the previous topic, marked as closed, so the next part neither
// repeats nor continues it.
const previousTurnsN = 6

// WriteWithStats is Write plus a description of what the pipeline did.
func (w *Writer) WriteWithStats(ctx context.Context, d domain.Digest) (Script, WriteStats, error) {
	start := time.Now()
	var st WriteStats
	if strings.TrimSpace(d.Article) == "" {
		return Script{}, st, fmt.Errorf("podcast script: digest %q has no article", d.Slug)
	}
	names := [2]string{w.show.Hosts[0].Name, w.show.Hosts[1].Name}

	// The dictionary and the episode's glossary go over the article first so
	// the writer copies the right spoken form; the judge and the fixer see
	// the same text.
	dictArticle, _ := articleBrands.Replace(d.Article)
	dictTitle, _ := articleBrands.Replace(d.Title)
	ep := w.glossary(ctx, d.Slug, dictTitle, dictArticle, &st)
	if err := ctx.Err(); err != nil {
		return Script{}, st, fmt.Errorf("podcast script: %w", err)
	}
	article, _ := ep.forArticle(dictArticle)
	title, _ := ep.forArticle(dictTitle)
	parts := splitArticle(article)
	if len(parts.Sections) == 0 {
		// No "## " structure: talk the whole text through as one topic
		// rather than fail an episode whose digest already went out.
		w.logger.Warn("podcast: article has no sections, using it as one topic", "slug", d.Slug)
		parts.Sections = []articleSection{{Heading: strings.TrimSpace(d.Title), Body: parts.Intro}}
	}

	fr := w.framingFor(d)
	at := episodeInstant(d)
	label := fr.EpisodeLabel(at, w.loc)
	farewell := fr.Farewell(at, w.loc)
	episodeDate := at.In(w.loc).Format("2 January 2006")
	outline := outlineOf(parts.Sections, fr)
	setup := fr.OpeningSetup
	if setup == "" {
		setup = DailyFraming.OpeningSetup
	}
	header, err := fillPrompt(scriptPrompts.header, map[string]string{
		"SHOW_NAME": w.show.Name, "HOST_A": names[0], "HOST_B": names[1],
	})
	if err != nil {
		return Script{}, st, fmt.Errorf("podcast script: header prompt: %w", err)
	}
	common := func(extra map[string]string) map[string]string {
		m := map[string]string{"HEADER": header, "RULES": scriptPrompts.rules, "EPISODE_LABEL": label, "OUTLINE": outline}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	tg := scriptPrompts.targets

	w.logger.Info("podcast: writing script", "slug", d.Slug, "kind", d.Kind, "sections", len(parts.Sections),
		"episode", label, "has_outro", parts.Outro != "", "language", w.language)

	segs := make([]Segment, 0, len(parts.Sections)+2)

	opening, err := fillPrompt(scriptPrompts.opening, common(map[string]string{
		"SHOW_NAME": w.show.Name, "ARTICLE_TITLE": title, "INTRO_TEXT": parts.Intro, "TARGET_TURNS": tg.Opening,
		"OPENING_SETUP": setup, "NAMES": ep.note(title + "\n" + parts.Intro + "\n" + outline),
	}))
	if err != nil {
		return Script{}, st, fmt.Errorf("podcast script: opening prompt: %w", err)
	}
	ceilings := segmentCeilings(parts.Sections)
	turns, err := w.writeSegment(ctx, "opening", opening, minTurnsOf(tg.Opening), ceilings[0], &st)
	if err != nil {
		return Script{}, st, err
	}
	segs = append(segs, Segment{Turns: turns})

	for i, sec := range parts.Sections {
		prompt, err := fillPrompt(scriptPrompts.section, common(map[string]string{
			"SECTION_TEXT":    sec.Body,
			"PREVIOUS_TURNS":  renderTurnsAB(tailTurns(segs, previousTurnsN)),
			"SECTION_NUMBER":  strconv.Itoa(i + 1),
			"SECTION_COUNT":   strconv.Itoa(len(parts.Sections)),
			"SECTION_HEADING": sec.Heading,
			"TARGET_TURNS":    tg.Section,
			"TARGET_CHARS":    tg.SectionChars,
			"NAMES":           ep.note(sec.Heading + "\n" + sec.Body),
		}))
		if err != nil {
			return Script{}, st, fmt.Errorf("podcast script: section prompt: %w", err)
		}
		turns, err := w.writeSegment(ctx, fmt.Sprintf("section %d", i+1), prompt, minTurnsOf(tg.Section), ceilings[i+1], &st)
		if err != nil {
			return Script{}, st, err
		}
		segs = append(segs, Segment{Turns: turns})
	}

	outro := parts.Outro
	if outro == "" {
		outro = fr.MissingOutro
	}
	closing, err := fillPrompt(scriptPrompts.closing, common(map[string]string{
		"OUTRO_TEXT":     outro,
		"PREVIOUS_TURNS": renderTurnsAB(tailTurns(segs, previousTurnsN)),
		"SIGNOFF_NOTE":   fr.SignoffNote,
		"FAREWELL":       farewell,
		"HOST_B":         names[1],
		"TARGET_TURNS":   tg.Closing,
		"NAMES":          ep.note(outro),
	}))
	if err != nil {
		return Script{}, st, fmt.Errorf("podcast script: closing prompt: %w", err)
	}
	if turns, err = w.writeSegment(ctx, "closing", closing, minTurnsOf(tg.Closing), ceilings[len(ceilings)-1], &st); err != nil {
		return Script{}, st, err
	}
	segs = append(segs, Segment{Turns: turns})

	// Dictionary and glossary names, host labels and bare goodbyes are fixed
	// for free before the gates, so they never cost a fix call.
	forEachTurn(segs, func(t *Turn) {
		t.Text = stripHostLabel(t.Text, names)
		var n int
		t.Text, n = ep.forScript(t.Text)
		st.BrandsReplaced += n
	})
	forEachSignoffTurn(segs, func(t *Turn) {
		var ok bool
		if t.Text, ok = extendBareGoodbye(t.Text, names, farewell); ok {
			st.GoodbyesLonger++
		}
	})
	w.dedupeListenerThanks(segs, &st)

	flags := w.judgeScript(ctx, article, segs, episodeDate, &st)
	if err := ctx.Err(); err != nil {
		return Script{}, st, fmt.Errorf("podcast script: %w", err)
	}

	problems := collectProblems(segs, flags)
	for _, ps := range problems {
		if hasGateProblem(ps) {
			st.GateTurns++
		}
	}
	segs = w.fixScript(ctx, article, ep, segs, problems, &st)
	if err := ctx.Err(); err != nil {
		return Script{}, st, fmt.Errorf("podcast script: %w", err)
	}

	w.cleanup(segs, names, ep, farewell, &st)

	script := Script{Names: names}
	for _, s := range segs {
		var turns []Turn
		for _, t := range s.Turns {
			if t.Text != "" { // a turn that was nothing but a label
				turns = append(turns, t)
			}
		}
		if len(turns) > 0 {
			script.Segments = append(script.Segments, Segment{Turns: turns})
		}
	}
	st.Turns = script.NumTurns()
	st.Runes = script.Runes()
	st.Elapsed = time.Since(start)
	w.logger.Info("podcast: script ready", "slug", d.Slug, "turns", st.Turns, "runes", st.Runes,
		"est_minutes", fmt.Sprintf("%.1f", float64(st.Runes)/scriptRunesPerMinute),
		"writer_calls", st.WriterCalls, "regenerated", st.Regenerated,
		"judge_flags", st.JudgeFlags, "judge_unchecked", st.JudgeUnchecked,
		"fix_applied", st.FixApplied, "fix_rejected", st.FixRejected, "sentences_dropped", st.SentenceDrops,
		"residual_hard", st.ResidualHard, "elapsed", st.Elapsed.Round(time.Second).String())
	if script.NumTurns() == 0 {
		return Script{}, st, fmt.Errorf("podcast script: no turns left")
	}
	// Each segment was under its ceiling when written; the fixes may grow
	// lines, each by at most maxRewriteGrowth.
	if maxRunes := sumInts(ceilings); st.Runes > maxRunes {
		return Script{}, st, fmt.Errorf("podcast script: %d runes after the fixes, over the %d ceiling for this article", st.Runes, maxRunes)
	}
	// A script where most turns still carry digits or Latin is not a
	// script: the GLM fallback once returned leaked English planning text
	// with 88 of 92 turns failing a gate. The real 2026-09-29-2 script had
	// 23 of 66 failing before any fix (35%), so even a fix pass that failed
	// completely stays under the bar.
	if float64(st.ResidualHard) > maxResidualShare*float64(st.Turns) {
		return Script{}, st, fmt.Errorf("podcast script: %d of %d turns still fail a speech gate", st.ResidualHard, st.Turns)
	}
	return script, st, nil
}

// maxResidualShare of turns may still fail a hard gate after the fix pass.
const maxResidualShare = 0.5

// Length ceilings. The segment targets are soft (sections come out at 1.0–
// 2.0× their source), so a ceiling is far above them: in 60 measured scripts
// the longest opening had 1,331 runes, the longest closing 2,120 and the
// longest section 5,430 (from a 2,782-rune source). A runaway answer is far
// beyond: the GLM fallback wrote 35–49k runes per segment, 145,691 in all, a
// 193-minute episode that only Telegram's 50 MB limit stopped after the full
// render.
const (
	openingMaxRunes       = 4000
	closingMaxRunes       = 5000
	sectionMaxRunes       = 6000 // 3× the section_chars target
	sectionMaxSourceShare = 3    // a long section may run to 3× its source
)

// segmentCeilings are the rune ceilings of the opening, each section and the
// closing, in order.
func segmentCeilings(secs []articleSection) []int {
	out := make([]int, 0, len(secs)+2)
	out = append(out, openingMaxRunes)
	for _, s := range secs {
		out = append(out, max(sectionMaxRunes, sectionMaxSourceShare*utf8.RuneCountInString(s.Body)))
	}
	return append(out, closingMaxRunes)
}

// scriptRunesPerMinute of assembled audio (measured on two full episodes with the
// renderer's pauses), for the length estimate in the log.
const scriptRunesPerMinute = 754.0

func outlineOf(secs []articleSection, fr Framing) string {
	var b strings.Builder
	for i, s := range secs {
		fmt.Fprintf(&b, "%d. %s\n", i+1, s.Heading)
	}
	b.WriteString(fr.OutlineNote)
	return b.String()
}

// segmentIssues is what makes a segment worth one regeneration.
type segmentIssues struct {
	tooFew      bool // fewer than 60% of the minimum target turns
	missingHost bool
	unknown     int  // lines with an unknown label were dropped
	cutOff      bool // generation stopped mid-turn
	tooLong     bool // over the segment's rune ceiling: a runaway answer
}

func (i segmentIssues) ok() bool {
	return !i.tooFew && !i.missingHost && i.unknown == 0 && !i.cutOff && !i.tooLong
}

// badness orders candidates: a missing host or a stub is worse than a lost
// line or a cut-off last turn, which the caller can trim.
func (i segmentIssues) badness() int {
	n := 0
	if i.tooLong {
		n += 16
	}
	if i.missingHost {
		n += 8
	}
	if i.tooFew {
		n += 4
	}
	if i.cutOff {
		n += 2
	}
	if i.unknown > 0 {
		n++
	}
	return n
}

func (i segmentIssues) String() string {
	var p []string
	if i.tooFew {
		p = append(p, "too few turns")
	}
	if i.missingHost {
		p = append(p, "a host is missing")
	}
	if i.unknown > 0 {
		p = append(p, "unknown labels dropped")
	}
	if i.cutOff {
		p = append(p, "cut off")
	}
	if i.tooLong {
		p = append(p, "too long")
	}
	return strings.Join(p, ", ")
}

func checkSegment(turns []Turn, st dialogueStats, minTurns, maxRunes int, finish genai.FinishReason) segmentIssues {
	var is segmentIssues
	is.tooFew = float64(len(turns)) < 0.6*float64(minTurns)
	is.tooLong = maxRunes > 0 && runesOfTurns(turns) > maxRunes
	var seen [2]bool
	for _, t := range turns {
		seen[t.Host] = true
	}
	is.missingHost = !seen[0] || !seen[1]
	is.unknown = len(st.unknown)
	// A normal stop is trusted even without a final period; anything else
	// (the provider's "length" arrives as an unspecified reason) with an
	// unfinished last turn is a cut-off.
	if len(turns) > 0 && finish != genai.FinishReasonStop {
		is.cutOff = !endsTurn(turns[len(turns)-1].Text)
	}
	return is
}

// endsTurn: a finished turn ends in . ! ? … or a closing quote.
func endsTurn(text string) bool {
	r, _ := utf8.DecodeLastRuneInString(strings.TrimSpace(text))
	return strings.ContainsRune(".!?…»", r)
}

// writeSegment runs one writer call and regenerates once if the result is
// unusable. Of two bad candidates the less bad one is kept; a cut-off last
// turn is dropped rather than spoken half-finished. A segment still over its
// rune ceiling after the retry is an error, never "the best we have": it
// would go to the synthesizer as a multi-hour episode.
func (w *Writer) writeSegment(ctx context.Context, name, prompt string, minTurns, maxRunes int, st *WriteStats) ([]Turn, error) {
	names := [2]string{w.show.Hosts[0].Name, w.show.Hosts[1].Name}
	var (
		best    []Turn
		issues  segmentIssues
		lastErr error
	)
	for attempt := 1; attempt <= 2; attempt++ {
		began := time.Now()
		raw, finish, err := completeText(ctx, w.llm, prompt)
		st.WriterCalls++
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("podcast %s: %w", name, ctx.Err())
			}
			lastErr = err
			w.logger.Warn("podcast: writer call failed", "segment", name, "attempt", attempt, "err", err)
			continue
		}
		turns, ps := parseDialogue(raw, names)
		is := checkSegment(turns, ps, minTurns, maxRunes, finish)
		for _, line := range ps.unknown {
			w.logger.Warn("podcast: dropped a line with an unknown speaker", "segment", name, "line", clipForLog(line, 200))
		}
		w.logger.Info("podcast: segment written", "segment", name, "attempt", attempt, "turns", len(turns),
			"runes", runesOfTurns(turns), "latency", time.Since(began).Round(100*time.Millisecond).String(),
			"continuations", ps.continuation, "nonstandard_labels", ps.nonstandard, "issues", is.String())
		if best == nil || is.badness() < issues.badness() || (is.badness() == issues.badness() && len(turns) > len(best)) {
			best, issues = turns, is
		}
		if is.ok() {
			break
		}
		if attempt == 1 {
			st.Regenerated++
			w.logger.Warn("podcast: regenerating segment", "segment", name, "issues", is.String())
		}
	}
	if len(best) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("no turns parsed")
		}
		return nil, fmt.Errorf("podcast %s: %w", name, lastErr)
	}
	if issues.tooLong {
		return nil, fmt.Errorf("podcast %s: %d runes, over the %d ceiling", name, runesOfTurns(best), maxRunes)
	}
	if issues.cutOff && len(best) > 1 {
		w.logger.Warn("podcast: dropping cut-off last turn", "segment", name, "turn", clipForLog(best[len(best)-1].Text, 120))
		best = best[:len(best)-1]
		st.CutOffTrimmed++
	}
	return best, nil
}

// completeText sends one user message, the way the digest does. It returns the
// last text part and the finish reason of the last response.
func completeText(ctx context.Context, llm adkmodel.LLM, prompt string) (string, genai.FinishReason, error) {
	return complete(ctx, llm, prompt, &genai.GenerateContentConfig{})
}

// completeJSON is completeText with the answer held to a JSON schema: on
// Claude it is structured output, so the reply is exactly one object; the
// OpenAI-compatible adapter ignores the schema and the prompt carries the format.
func completeJSON(ctx context.Context, llm adkmodel.LLM, prompt string, schema map[string]any) (string, genai.FinishReason, error) {
	return complete(ctx, llm, prompt, &genai.GenerateContentConfig{
		ResponseMIMEType:   "application/json",
		ResponseJsonSchema: schema,
	})
}

func complete(ctx context.Context, llm adkmodel.LLM, prompt string, cfg *genai.GenerateContentConfig) (string, genai.FinishReason, error) {
	if llm == nil {
		return "", "", fmt.Errorf("no model configured")
	}
	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText(prompt, genai.RoleUser)},
		Config:   cfg,
	}
	var out string
	var finish genai.FinishReason
	for resp, err := range llm.GenerateContent(ctx, req, false) {
		if err != nil {
			return "", "", err
		}
		if resp == nil {
			continue
		}
		if resp.FinishReason != "" {
			finish = resp.FinishReason
		}
		if resp.Content == nil {
			continue
		}
		for _, part := range resp.Content.Parts {
			if part != nil && part.Text != "" && !part.Thought {
				out = part.Text
			}
		}
	}
	if strings.TrimSpace(out) == "" {
		return "", finish, fmt.Errorf("model returned no text")
	}
	return strings.TrimSpace(out), finish, nil
}

// renderTurnsAB shows turns to the writer the way it writes them. The writer
// never sees host names as labels: names as prefixes invite names inside the
// text.
func renderTurnsAB(turns []Turn) string {
	var b strings.Builder
	for i, t := range turns {
		if i > 0 {
			b.WriteString("\n")
		}
		if t.Host == 0 {
			b.WriteString("A: ")
		} else {
			b.WriteString("B: ")
		}
		b.WriteString(t.Text)
	}
	return b.String()
}

// numberedTurns shows turns to the judge and the fixer: "N. Имя: текст" with
// global line numbers, so flags and rewrites address one line of the episode.
func numberedTurns(turns []Turn, names [2]string, first int) string {
	var b strings.Builder
	for i, t := range turns {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%d. %s: %s", first+i, names[t.Host], t.Text)
	}
	return b.String()
}

func tailTurns(segs []Segment, n int) []Turn {
	var all []Turn
	for _, s := range segs {
		all = append(all, s.Turns...)
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all
}

func forEachTurn(segs []Segment, fn func(*Turn)) {
	for i := range segs {
		for j := range segs[i].Turns {
			fn(&segs[i].Turns[j])
		}
	}
}

// dedupeListenerThanks removes «спасибо, что слушали» from every sign-off
// turn after the first one that says it. The closing prompt asks for the
// thanks once, but its example goodbye used to carry them, and both hosts
// copied it: 3 of the 4 scripts written since ended with the same line twice
// in a row («Спасибо, что слушали, и до следующего выпуска.» / «Спасибо, что
// слушали, и до следующего выпуска, Марина.»). Rejecting the closing would
// rewrite the sourced "what to watch" exchange for one clause, and a
// regeneration repeats it often; cutting the clause is free.
func (w *Writer) dedupeListenerThanks(segs []Segment, st *WriteStats) {
	thanked := false
	forEachSignoffTurn(segs, func(t *Turn) {
		if !thanked {
			thanked = listenerThanksRe.MatchString(t.Text)
			return
		}
		if out, ok := dropListenerThanks(t.Text); ok {
			w.logger.Info("podcast: repeated thanks removed from the sign-off", "old", t.Text, "new", out)
			t.Text = out
			st.ThanksDeduped++
		}
	})
}

// forEachSignoffTurn visits the last signoffTurns turns of the episode.
func forEachSignoffTurn(segs []Segment, fn func(*Turn)) {
	if len(segs) == 0 {
		return
	}
	last := segs[len(segs)-1].Turns
	for i := max(0, len(last)-signoffTurns); i < len(last); i++ {
		fn(&last[i])
	}
}

func sumInts(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}

func runesOfTurns(turns []Turn) int {
	n := 0
	for _, t := range turns {
		n += utf8.RuneCountInString(t.Text)
	}
	return n
}

func clipForLog(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// cleanup is the deterministic last pass over the script text. ep spells the
// names (dictionary and glossary), so a Latin name a fix left behind gets the
// same spelling as everywhere else in the episode.
func (w *Writer) cleanup(segs []Segment, names [2]string, ep episodeNames, farewell string, st *WriteStats) {
	forEachSignoffTurn(segs, func(t *Turn) {
		old := t.Text
		var n int
		if t.Text, n = fixSignoffCadence(t.Text, farewell); n > 0 {
			st.FarewellsFixed += n
			w.logger.Info("podcast: sign-off farewell replaced", "old", old, "new", t.Text)
		}
	})
	// Again after the fix pass: a rewritten goodbye can bring the thanks back.
	w.dedupeListenerThanks(segs, st)
	line := 0
	forEachTurn(segs, func(t *Turn) {
		line++
		t.Text = strings.Join(strings.Fields(stripHostLabel(t.Text, names)), " ")
		var ok bool
		if t.Text, ok = fixHostGender(t.Text, t.Host); ok {
			st.GenderFixed++
		}
		if t.Text, ok = trimOpeners(t.Text); ok {
			st.OpenersTrimmed++
		}
		if t.Text, ok = markConfirmation(t.Text); ok {
			st.QuestionsMarked++
		}
		var n int
		t.Text, n = ep.forScript(t.Text)
		st.BrandsReplaced += n
		// What is left is kept: ForSpeech and the renderer's QA cope with a
		// stray name better than a hole in the conversation would.
		if v := hardViolations(t.Text); len(v) > 0 {
			st.ResidualHard++
			w.logger.Warn("podcast: turn still fails a speech gate, keeping it", "line", line,
				"gates", strings.Join(v, ","), "latin", strings.Join(disallowedLatin(t.Text), ","),
				"turn", clipForLog(t.Text, 160))
		}
	})
}
