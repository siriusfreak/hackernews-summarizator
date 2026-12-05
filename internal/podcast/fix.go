package podcast

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
)

// lineProblem is one reason a line goes to the fixer.
type lineProblem struct {
	msg   string // as the fixer reads it
	quote string // the flagged fragment of a judge flag; "" for a speech gate
}

// collectProblems gathers judge flags and hard-gate violations per global line
// number. The flag message carries what the source says, so a number fix
// copies the source's figure instead of blurring it («более половины» had
// become «значительная часть»).
func collectProblems(segs []Segment, flags []judgeFlag) map[int][]lineProblem {
	flat, _ := flattenTurns(segs)
	probs := map[int][]lineProblem{}
	for _, f := range flags {
		if f.Line < 1 || f.Line > len(flat) {
			continue
		}
		says := f.SourceSays
		if says == "" {
			says = "nothing"
		}
		probs[f.Line] = append(probs[f.Line], lineProblem{
			msg:   fmt.Sprintf("unsupported %s: «%s» (the source says: %s)", f.Kind, f.Quote, says),
			quote: f.Quote,
		})
	}
	for i, t := range flat {
		for _, code := range hardViolations(t.Text) {
			probs[i+1] = append(probs[i+1], lineProblem{msg: gateMessage(code, t.Text)})
		}
	}
	return probs
}

func hasGateProblem(ps []lineProblem) bool {
	for _, p := range ps {
		if p.quote == "" {
			return true
		}
	}
	return false
}

// fixRounds bounds the rewrite loop: round 1 applied about 95% of fixes; a
// line refused twice is not worth a third call.
const fixRounds = 2

// fixScript rewrites the problem lines: one writer call per segment that has
// any, segments in parallel, at most two rounds. Each rewrite passes the
// acceptance guards or is refused; an unsupported fact still standing after
// the last round loses the sentence that carries it — the project never
// publishes invented facts, and a missing sentence is the lesser harm. The
// speech-gate leftovers are kept and logged by the cleanup.
func (w *Writer) fixScript(ctx context.Context, source string, ep episodeNames, segs []Segment, problems map[int][]lineProblem, st *WriteStats) []Segment {
	if len(problems) == 0 {
		return segs
	}
	type ref struct{ seg, idx int }
	var refs []ref
	for si, s := range segs {
		for ti := range s.Turns {
			refs = append(refs, ref{si, ti})
		}
	}
	_, starts := flattenTurns(segs)
	text := func(ln int) *string { r := refs[ln-1]; return &segs[r.seg].Turns[r.idx].Text }

	st.FixLines = len(problems)
	deleted := map[int]bool{}
	pending := problems
	for round := 1; round <= fixRounds && len(pending) > 0; round++ {
		bySeg := make([]map[int][]lineProblem, len(segs))
		for ln, ps := range pending {
			si := refs[ln-1].seg
			if bySeg[si] == nil {
				bySeg[si] = map[int][]lineProblem{}
			}
			bySeg[si][ln] = ps
		}
		rewrites := make([]map[int]string, len(segs))
		var g errgroup.Group
		for si := range segs {
			if len(bySeg[si]) == 0 {
				continue
			}
			st.WriterCalls++
			g.Go(func() error {
				rewrites[si] = w.fixSegment(ctx, source, ep, segs[si].Turns, starts[si], bySeg[si])
				return nil
			})
		}
		_ = g.Wait() // a failed call leaves its lines "missing" for the next round
		if ctx.Err() != nil {
			return segs
		}

		next := map[int][]lineProblem{}
		for _, ln := range sortedLineNumbers(pending) {
			ps := pending[ln]
			cur := text(ln)
			rewrite, got := rewrites[refs[ln-1].seg][ln]
			var reason string
			switch {
			case !got || strings.TrimSpace(rewrite) == "":
				reason = "missing"
				st.FixMissing++
			default:
				reason = rejectRewrite(*cur, rewrite, ps)
				if reason != "" {
					st.FixRejected++
				}
			}
			if reason == "" {
				w.logger.Info("podcast: line fixed", "round", round, "line", ln,
					"problems", problemList(ps), "old", *cur, "new", rewrite)
				*cur = rewrite
				st.FixApplied++
				continue
			}
			w.logger.Warn("podcast: fix not applied", "round", round, "line", ln, "reason", reason,
				"problems", problemList(ps), "old", *cur, "new", rewrite)
			if round < fixRounds {
				next[ln] = withRefusal(ps, rewrite, reason)
				continue
			}
			for _, p := range ps {
				if p.quote == "" {
					continue
				}
				out, ok, empty := dropSentenceWith(*cur, p.quote)
				switch {
				case !ok:
					w.logger.Warn("podcast: unsupported fact could not be located for removal", "line", ln, "quote", p.quote)
					continue
				case empty:
					deleted[ln] = true
					st.TurnsDropped++
					w.logger.Warn("podcast: turn removed, it was only an unsupported fact", "line", ln, "turn", *cur)
				default:
					st.SentenceDrops++
					w.logger.Warn("podcast: sentence with an unsupported fact removed", "line", ln, "quote", p.quote, "now", out)
					*cur = out
				}
				if deleted[ln] {
					break
				}
			}
		}
		pending = next
	}

	if len(deleted) == 0 {
		return segs
	}
	for si := range segs {
		kept := segs[si].Turns[:0]
		for ti, t := range segs[si].Turns {
			if !deleted[starts[si]+ti] {
				kept = append(kept, t)
			}
		}
		segs[si].Turns = kept
	}
	return segs
}

// withRefusal tells round 2 why the round-1 rewrite was refused. Without it
// round 2 resends the identical prompt and gets the identical answer: the
// fixer repeated its «С У З Е», or again dropped the first sentence of a
// line while transcribing the second («content lost (kept 0.57)» twice on the
// real 2026-09-29-2 article), and the original line was kept with its Latin.
func withRefusal(ps []lineProblem, rewrite, reason string) []lineProblem {
	if strings.TrimSpace(rewrite) == "" {
		return ps // nothing came back: the same request is the right retry
	}
	out := slices.Clone(ps)
	refused := func(why string) {
		out = append(out, lineProblem{msg: fmt.Sprintf("your previous rewrite «%s» was refused: %s", rewrite, why)})
	}
	switch {
	case strings.HasPrefix(reason, rejectGatesPrefix):
		for _, code := range hardViolations(rewrite) {
			refused(gateMessage(code, rewrite))
		}
	case strings.HasPrefix(reason, "content lost"), strings.HasPrefix(reason, "collapsed"):
		refused("it dropped part of the line; keep every sentence and change only what the problem names")
	case strings.HasPrefix(reason, "grew"):
		refused("it is much longer than the line; keep about the same length")
	case reason == "unchanged":
		refused("it did not change the unsupported fragment")
	}
	return out
}

// fixSegment asks the writer for rewrites of the given lines of one segment
// and returns the ones it answered, by global line number.
func (w *Writer) fixSegment(ctx context.Context, source string, ep episodeNames, turns []Turn, first int, lines map[int][]lineProblem) map[int]string {
	names := [2]string{w.show.Hosts[0].Name, w.show.Hosts[1].Name}
	var pl []string
	for _, ln := range sortedLineNumbers(lines) {
		pl = append(pl, fmt.Sprintf("%d: %s", ln, problemList(lines[ln])))
	}
	script := numberedTurns(turns, names, first)
	prompt, err := fillPrompt(scriptPrompts.fix, map[string]string{
		"HOST_A": names[0], "HOST_B": names[1], "SPEECH_RULES": scriptPrompts.speechRules,
		"SOURCE": source, "NUMBERED_SCRIPT": script, "NAMES": ep.note(script),
		"PROBLEMS": strings.Join(pl, "\n"),
	})
	if err != nil {
		w.logger.Error("podcast: fix prompt", "err", err)
		return nil
	}
	raw, _, err := completeText(ctx, w.llm, prompt)
	if err != nil {
		w.logger.Warn("podcast: fix call failed", "lines", len(lines), "err", err)
		return nil
	}
	return parseFixReply(raw, lines, names)
}

// fixLineRe reads "17|текст" (and the "17. A: текст" shapes models drift to).
var fixLineRe = regexp.MustCompile(`^\s*(\d{1,4})\s*[|:.)]\s*(?:[ABАВБ]\s*:\s*)?(.+?)\s*$`)

// parseFixReply keeps rewrites of requested lines only: a model that
// "improves" a neighbouring line is ignored.
func parseFixReply(raw string, requested map[int][]lineProblem, names [2]string) map[int]string {
	out := map[int]string{}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r", ""), "\n") {
		m := fixLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ln, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if _, ok := requested[ln]; !ok {
			continue
		}
		if txt := strings.TrimSpace(stripHostLabel(m[2], names)); txt != "" {
			out[ln] = txt
		}
	}
	return out
}

// Acceptance guards for a rewrite, from the r4 fix pass: the fixer sometimes
// "fixes" a flag by deleting the content around it — one rewrite dropped the
// sentence that introduced a project, leaving the next line referring to
// nothing.
const (
	minRewriteShare = 0.6 // of the expected length (old minus the flagged quotes)
	minKeptContent  = 0.6 // of the content words outside the flagged quotes
	minContentWords = 6   // shorter turns may be rewritten freely
	// A rewrite may grow to twice the line plus a sentence: a transcription
	// or a padded goodbye grows, a runaway answer (leaked reasoning, the
	// neighbouring lines copied in) grows far more.
	maxRewriteGrowth = 2
	maxRewriteExtra  = 120 // runes
)

const rejectGatesPrefix = "fails speech gates: "

// rejectRewrite returns why a rewrite is refused, or "" to apply it.
func rejectRewrite(old, rewrite string, ps []lineProblem) string {
	if v := hardViolations(rewrite); len(v) > 0 {
		return rejectGatesPrefix + strings.Join(v, ",")
	}
	if n, o := utf8.RuneCountInString(rewrite), utf8.RuneCountInString(old); n > maxRewriteGrowth*o+maxRewriteExtra {
		return fmt.Sprintf("grew (%d runes from %d)", n, o)
	}
	var quotes []string
	removed := 0
	for _, p := range ps {
		if p.quote != "" {
			quotes = append(quotes, p.quote)
			removed += utf8.RuneCountInString(p.quote)
		}
	}
	if len(quotes) > 0 && normQuote(old) == normQuote(rewrite) {
		return "unchanged"
	}
	expected := max(12, utf8.RuneCountInString(old)-removed)
	if n := utf8.RuneCountInString(rewrite); float64(n) < minRewriteShare*float64(expected) {
		return fmt.Sprintf("collapsed (%d of %d runes)", n, expected)
	}
	if kept := fixContentKept(old, rewrite, quotes); kept < minKeptContent {
		return fmt.Sprintf("content lost (kept %.2f)", kept)
	}
	return ""
}

var fixStemWordRe = regexp.MustCompile(`[\p{L}\p{N}_]{4,}`)

// fixContentKept is the share of old's content words (4+ letters, compared
// by their first five letters so inflection does not count as a change),
// outside the flagged quotes, that survive in the rewrite.
//
// Words of old with a Latin letter or a digit do not count: they are exactly
// what the latin and digit gates ask the fixer to change, and a transcription
// never keeps the Latin stem. Counting them refused a correct rewrite of a
// product rundown («Bartender, Sane Bar, Hidden Bar, Ice и Dozer в macOS
// Tahoe» → «Бартендер, Сейн Бар…») as «content lost (kept 0.33)».
func fixContentKept(old, rewrite string, quotes []string) float64 {
	stems := func(s string, skipASCII bool) map[string]bool {
		out := map[string]bool{}
		for _, w := range fixStemWordRe.FindAllString(strings.ToLower(s), -1) {
			if skipASCII && strings.IndexFunc(w, isASCIILetterOrDigit) >= 0 {
				continue
			}
			if r := []rune(w); len(r) > 5 {
				w = string(r[:5])
			}
			out[w] = true
		}
		return out
	}
	q := stems(strings.Join(quotes, " "), false)
	ow := stems(old, true)
	for w := range q {
		delete(ow, w)
	}
	if len(ow) < minContentWords {
		return 1
	}
	nw := stems(rewrite, false)
	kept := 0
	for w := range ow {
		if nw[w] {
			kept++
		}
	}
	return float64(kept) / float64(len(ow))
}

func isASCIILetterOrDigit(r rune) bool {
	return r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

func problemList(ps []lineProblem) string {
	msgs := make([]string, len(ps))
	for i, p := range ps {
		msgs[i] = p.msg
	}
	return strings.Join(msgs, "; ")
}

func sortedLineNumbers[V any](m map[int]V) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}
