package digest

// The check of the opening and the closing. They are written from the
// sections alone, yet nothing checked them: the section grounding check
// looks for numbers and source attributions only, and its precision filter
// (filterCheckable) drops everything else. The 49884363 E2E intro called a
// real company a sham («подставная платформа Doppel») and turned «могут
// использовать» into «уже цитировали в сенатских слушаниях и судах»; its
// outro invented «принудительное раскрытие логов доступа за декабрь». The
// podcast then repeated all three, because its judge takes the article as
// ground truth. None of these carries a digit, so this check asks for them
// and keeps every flag that is really in the text.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"hackernews-summarizator/internal/textguard"
)

const framingCheckPrompt = `You are checking the %s of an article against the article's own sections, which are its ONLY source.

Report every fragment of the TEXT that states as fact something the SECTIONS do not:
- an entity, event, cause, or object (logs, hearings, documents, rulings) the sections never mention;
- a characterisation of a company or person the sections do not make («подставная», «провальный»);
- a hedged or possible claim turned into a done fact (the sections say courts «могут использовать» it,
  the text says they «уже цитировали» it).
A clearly conditional forecast or an open question («если…», «вопрос в том, …») is not a claim, and
neither is a paraphrase of what the sections say. Quote the smallest fragment, exactly as it is in the TEXT.

Respond with ONLY valid JSON, no other text:
{"unsupported": ["exact fragment of the text", "..."]}
An empty list means the text checks out.

SECTIONS:
%s

TEXT:
%s`

// checkFraming fact-checks the opening or the closing (what) against the
// sections it was written from (recaps). Flagged fragments are rewritten
// away; the rewrite is checked again, and what is still flagged, or all of
// it when the rewrite failed or came back short, is cut out sentence by
// sentence. ok=false means flags remain that could not be removed; the
// caller falls back (the intro to the outline's lead, the outro to none).
// Without a judge, or when the check itself fails, the text is kept.
func (g *Generator) checkFraming(ctx context.Context, what, text string, recaps []string) (string, bool) {
	if g.judge == nil || strings.TrimSpace(text) == "" {
		return text, true
	}
	flags, err := g.framingFlags(ctx, what, text, recaps)
	if err != nil {
		g.logger.Warn("digest: framing check failed, keeping the text", "part", what, "err", err)
		return text, true
	}
	if len(flags) == 0 {
		return text, true
	}
	g.logger.Info("digest: removing unsupported framing", "part", what, "flags", flags)

	candidate, remaining := text, flags
	if fixed, ok := g.rewriteFraming(ctx, what, text, flags); ok {
		again, err := g.framingFlags(ctx, what, fixed, recaps)
		if err != nil || len(again) == 0 {
			// A failed re-check trusts the rewrite: it was asked to remove
			// exactly these fragments.
			return fixed, true
		}
		g.logger.Warn("digest: framing still flagged after the rewrite", "part", what, "flags", again)
		candidate, remaining = fixed, again
	}
	out, dropped, missing := dropClaimSentences(candidate, remaining)
	if len(missing) > 0 || strings.TrimSpace(out) == "" {
		return candidate, false
	}
	g.logger.Info("digest: dropped flagged sentences of the framing", "part", what, "dropped", dropped)
	return out, true
}

// framingFlags asks the judge for what text states beyond the sections.
// Flags not found in text are dropped (the judge paraphrased or invented
// them): with no digit filter to lean on, being in the text is what makes a
// flag worth acting on.
func (g *Generator) framingFlags(ctx context.Context, what, text string, recaps []string) ([]string, error) {
	raw, err := g.completeWith(ctx, g.judge, fmt.Sprintf(framingCheckPrompt, what, strings.Join(recaps, "\n\n"), text))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Unsupported []string `json:"unsupported"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		extracted, ok := extractJSON(raw)
		if !ok {
			return nil, fmt.Errorf("no JSON in %.120q", raw)
		}
		if err := json.Unmarshal([]byte(extracted), &parsed); err != nil {
			return nil, fmt.Errorf("unparsable: %w", err)
		}
	}
	var flags []string
	for _, f := range parsed.Unsupported {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !containsClaim(text, f) {
			g.logger.Info("digest: ignoring a framing flag that is not in the text", "part", what, "flag", f)
			continue
		}
		flags = append(flags, f)
	}
	return flags, nil
}

// rewriteFraming asks the writer for text without the flagged fragments.
// ok=false when the call fails or the rewrite is empty, foreign-script or
// less than half as long (it collapsed the text).
func (g *Generator) rewriteFraming(ctx context.Context, what, text string, flags []string) (string, bool) {
	var list strings.Builder
	for _, f := range flags {
		list.WriteString("- " + f + "\n")
	}
	fixed, err := g.complete(ctx, fmt.Sprintf(`Below is the %s of your article. A fact-checker found that these fragments state what the article's sections do not:

%s
Rewrite it removing or defusing every one of them: delete the claim, or say it the way the sections say it
(a possibility stays a possibility). Add nothing new. Keep the rest intact: same language, about the same
length, plain text, no markdown, no HTML, Cyrillic and Latin script only. Respond with the text only.

TEXT:
%s`, what, list.String(), text))
	if err != nil {
		g.logger.Warn("digest: framing rewrite failed", "part", what, "err", err)
		return "", false
	}
	fixed = strings.TrimSpace(fixed)
	if fixed == "" || textguard.HasForeignScript(fixed) || len(strings.Fields(fixed)) < len(strings.Fields(text))/2 {
		g.logger.Warn("digest: framing rewrite looked degenerate", "part", what, "words", len(strings.Fields(fixed)))
		return "", false
	}
	return fixed, true
}
