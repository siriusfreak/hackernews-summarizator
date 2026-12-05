package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	adkmodel "google.golang.org/adk/model"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/fetcher/tavily"
	"hackernews-summarizator/internal/textguard"
)

type Summarizer struct {
	runner       *runner.Runner
	llm          adkmodel.LLM
	judge        adkmodel.LLM
	sessvc       session.Service
	language     string
	maxToolCalls int
	logger       *slog.Logger
}

// RepoReader reads files of public GitHub repositories for the
// read_repo_file tool; *github.Client implements it.
type RepoReader interface {
	ReadPath(ctx context.Context, repo, path string) (string, error)
}

// New builds the summarizer. llm is the generator model; judge is a SEPARATE
// model used for quality review (deliberately not the generator — a model does
// not reliably catch its own blind spots, e.g. CJK leakage). repos gives the
// agent read_repo_file, to check a repository's claims against its files; nil
// leaves the tool out.
func New(llm adkmodel.LLM, judge adkmodel.LLM, tavilyClient *tavily.Client, repos RepoReader, language string, maxToolCalls int, logger *slog.Logger) (*Summarizer, error) {
	searchTool, err := functiontool.New(functiontool.Config{
		Name:        "search_web",
		Description: "Search the web for additional context, related articles, or background information on a topic. Returns titles, URLs, and snippets.",
	}, makeSearchHandler(tavilyClient))
	if err != nil {
		return nil, fmt.Errorf("create search tool: %w", err)
	}

	extractTool, err := functiontool.New(functiontool.Config{
		Name:        "extract_url",
		Description: "Extract and read the full content of a specific web page by URL. Use this to read related articles or resources you found via search.",
	}, makeExtractHandler(tavilyClient))
	if err != nil {
		return nil, fmt.Errorf("create extract tool: %w", err)
	}

	instruction := fmt.Sprintf(`You are an expert tech news analyst and summarizer for a Telegram channel.

Your workflow for each article:
1. READ the provided article content and HackerNews comments carefully
2. USE search_web to find 2-3 related resources that add context (e.g. prior art, related projects, author's other work, relevant HN discussions)
3. USE extract_url to read the most relevant 1-2 resources you found
4. WRITE a dense, information-rich summary

Output format (write in %s):
- TL;DR: one tight sentence (max two if the topic genuinely needs it). State WHAT and WHY-IT-MATTERS, not the obvious.
- Key facts as bullets (use "- "). Each bullet MUST carry a concrete fact: a number, name, version, comparison, result, mechanism. No filler bullets. 3–6 bullets is the sweet spot.
- HN comments — ONLY if comments contain something substantive (a non-obvious insight, a sharp critique, a relevant counter-example, a domain expert weighing in). If comments are sparse, generic, or just bikeshedding — SKIP THIS SECTION ENTIRELY. NEVER describe the discussion's volume or state. Forbidden filler (in ANY language): "comments are minimal", "discussion is academic", "обсуждение только началось", "обсуждение ещё не началось", "комментариев мало", "комментариев 0", "комментариев нет", "без комментариев", "дискуссия скудная/пустая". If the comments aren't substantive, the section simply does not exist — say nothing about its absence. 1–3 short bullets max when present.
- Section "Ссылки по теме:" with 2–3 related links you found (format: "- Title: URL"). Skip if you genuinely couldn't find anything relevant.
- LAST LINE must be tags: "Теги: #Tag1 #Tag2 #Tag3" — 2-5 tags for languages, technologies, companies, tools, concepts mentioned (e.g. #Python #Google #OpenSource #LLM #PostgreSQL #Rust #Apple). Tags are always in English, CamelCase, prefixed with #.

Density rules (CRITICAL):
- Target ~200–280 words total. Hard cap 350.
- Every sentence must add new information. If a sentence could be deleted without losing facts — delete it.
- Prefer specifics over generalities: numbers, versions, benchmarks, names, dates.
- Don't restate the article title or paraphrase the obvious.
- No meta-commentary ("This article discusses…", "The author argues that…"). Just state the content directly.
- No filler transitions ("Кроме того,", "Стоит отметить, что…", "Интересно, что…").

NEVER LEAK YOUR REASONING (CRITICAL — output goes verbatim to a public channel):
- Your output starts directly with the TL;DR sentence. No preamble whatsoever.
- DO NOT write your thought process, plans, decisions, or self-corrections in the visible output, in ANY language.
  Forbidden openings (English): "Let me…", "Let's…", "I'll…", "I need to…", "Actually,", "Wait,", "Hmm,", "OK,", "To avoid confusion…", "To fix this…", "Note that I…".
  Forbidden openings (Russian): "Теперь у меня…", "У меня достаточно…", "Сейчас я…", "Итак,", "Хорошо,", "Дай мне…", "Сначала я…", "Я составлю…", "Я опускаю…", "Я считаю…", "Я думаю…".
- DO NOT explain edits or what you're omitting ("I'll drop the date…", "HN-обсуждение пустое, секцию опускаю…", "так что комментарии пропускаю…"). Just produce the final result; absence speaks for itself.
- DO NOT use a "---" / "———" / "***" horizontal-rule separator anywhere. If you ever feel like writing "[scaffolding/reasoning] --- [actual summary]" — write only the actual summary.
- DO NOT address the reader or refer to yourself. Third-person, factual prose only.
- If you need to think, do it silently. The published message is only the final summary, nothing else.

Formatting rules:
- Write in %s
- SCRIPT: Use ONLY Cyrillic and Latin letters (plus digits and punctuation). NEVER output Chinese, Japanese, or Korean characters, and never splice a foreign character into a word (e.g. NOT "剔除нула"). Every token is either a Russian word or a Latin-script term.
- Use ONLY plain text. NO markdown (no **, ##, backticks). NO HTML tags.
- Use line breaks and "- " for structure
- Be objective and informative
- Always search for additional context before writing the summary
- TERMINOLOGY: Use terms the way a Russian tech blogger would naturally write. Three options: (1) use the adopted Russian word if it exists (приложение, уязвимость, сервер), (2) use a transliterated/russified English term when that's how people actually say it (файн-тюнинг, деплоймент, пулл-реквест, харассмент, опенсорс), (3) keep English as-is only for abbreviations and very short terms (CI/CD, API, PR). NEVER produce awkward literal translations that nobody uses ("тонкая настройка" for fine-tuning, "раздражение коллеги" for harassment, "запрос на извлечение" for pull request).`, language, language)

	tools := []tool.Tool{searchTool, extractTool}
	if repos != nil {
		repoTool, err := functiontool.New(functiontool.Config{
			Name: "read_repo_file",
			Description: "Read a file of a public GitHub repository, or list a directory: a benchmark result, a source file, " +
				"a config, a doc. Use it to check what a repository actually does and what backs its claims. repo is " +
				"\"owner/name\"; path is relative to the repository root (\"\" lists the root).",
		}, makeRepoHandler(repos))
		if err != nil {
			return nil, fmt.Errorf("create repo tool: %w", err)
		}
		tools = append(tools, repoTool)
	}

	a, err := llmagent.New(llmagent.Config{
		Name:        "news_summarizer",
		Model:       llm,
		Description: "Summarizes tech news articles with additional context from web research",
		Instruction: instruction,
		Tools:       tools,
	})
	if err != nil {
		return nil, fmt.Errorf("create agent: %w", err)
	}

	sessvc := session.InMemoryService()

	r, err := runner.New(runner.Config{
		AppName:        "summarizator",
		Agent:          a,
		SessionService: sessvc,
	})
	if err != nil {
		return nil, fmt.Errorf("create runner: %w", err)
	}

	return &Summarizer{
		runner:       r,
		llm:          llm,
		judge:        judge,
		sessvc:       sessvc,
		language:     language,
		maxToolCalls: maxToolCalls,
		logger:       logger,
	}, nil
}

// --- Tool handlers ---

type SearchInput struct {
	Query string `json:"query"`
}

type SearchOutput struct {
	Results []SearchResultItem `json:"results"`
}

type SearchResultItem struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

func makeSearchHandler(tc *tavily.Client) func(tool.Context, SearchInput) (SearchOutput, error) {
	return func(ctx tool.Context, input SearchInput) (SearchOutput, error) {
		results, err := tc.Search(ctx, input.Query, 5)
		if err != nil {
			return SearchOutput{}, fmt.Errorf("search failed: %w", err)
		}
		var items []SearchResultItem
		for _, r := range results {
			items = append(items, SearchResultItem{
				Title:   r.Title,
				URL:     r.URL,
				Snippet: r.Content,
			})
		}
		return SearchOutput{Results: items}, nil
	}
}

type ExtractInput struct {
	URL string `json:"url"`
}

type ExtractOutput struct {
	Content string `json:"content"`
}

func makeExtractHandler(tc *tavily.Client) func(tool.Context, ExtractInput) (ExtractOutput, error) {
	return func(ctx tool.Context, input ExtractInput) (ExtractOutput, error) {
		results, err := tc.Extract(ctx, []string{input.URL})
		if err != nil {
			return ExtractOutput{}, fmt.Errorf("extract failed: %w", err)
		}
		if len(results) == 0 {
			return ExtractOutput{Content: "Failed to extract content from URL"}, nil
		}
		text := results[0].RawContent
		if len(text) > 10000 {
			text = text[:10000]
		}
		return ExtractOutput{Content: text}, nil
	}
}

type RepoFileInput struct {
	Repo string `json:"repo"`
	Path string `json:"path"`
}

type RepoFileOutput struct {
	Content string `json:"content"`
}

func makeRepoHandler(repos RepoReader) func(tool.Context, RepoFileInput) (RepoFileOutput, error) {
	return func(ctx tool.Context, input RepoFileInput) (RepoFileOutput, error) {
		text, err := repos.ReadPath(ctx, input.Repo, input.Path)
		if err != nil {
			return RepoFileOutput{}, fmt.Errorf("read %s %q: %w", input.Repo, input.Path, err)
		}
		return RepoFileOutput{Content: text}, nil
	}
}

// --- Validation ---

type validationResult struct {
	Pass     bool   `json:"pass"`
	Feedback string `json:"feedback"`
}

func (s *Summarizer) validate(ctx context.Context, summary string) (*validationResult, error) {
	prompt := fmt.Sprintf(`You are a strict quality reviewer for a Telegram news channel.
Review the following summary and check ALL criteria:

1. LANGUAGE: The text must be written in %s. English technical terms (harassment, open source, pull request, deployment, machine learning, etc.) are ALLOWED and expected — do NOT flag them. FAIL if the text contains ANY Chinese, Japanese, or Korean characters, or any other non-Cyrillic/non-Latin script — even a single character spliced into a word (e.g. "剔除нула"). FAIL if whole sentences are in English instead of %s.
2. FORMAT: Plain text only? No markdown (**, ##, backticks), no HTML tags?
3. STRUCTURE: Starts with a TL;DR and uses "- " bullet points?
4. LENGTH: Under 400 words?
5. CLARITY: Is the text coherent, well-structured, and easy to read?
6. DISCUSSION FILLER: The HN-discussion section is OPTIONAL — it belongs only when comments add real insight. FAIL if the text describes the discussion as empty, sparse, or just starting, or mentions low/zero comment counts (e.g. "обсуждение только началось", "комментариев мало", "комментариев 0", "без комментариев"). Such meta-commentary must be removed and the section simply omitted.

Respond with ONLY valid JSON (no other text):
{"pass": true} if ALL criteria are met
{"pass": false, "feedback": "specific issues to fix"} if any fail

Summary to review:
%s`, s.language, s.language, summary)

	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{
			genai.NewContentFromText(prompt, genai.RoleUser),
		},
		Config: &genai.GenerateContentConfig{},
	}

	var result *validationResult
	for resp, err := range s.judge.GenerateContent(ctx, req, false) {
		if err != nil {
			return nil, fmt.Errorf("validation LLM call: %w", err)
		}
		if resp.Content != nil {
			for _, part := range resp.Content.Parts {
				if part.Text != "" && !part.Thought {
					var vr validationResult
					if err := json.Unmarshal([]byte(part.Text), &vr); err != nil {
						// Try to extract JSON from the text
						vr = extractValidation(part.Text)
					}
					result = &vr
				}
			}
		}
	}

	if result == nil {
		// If we can't parse validation, pass by default
		return &validationResult{Pass: true}, nil
	}
	return result, nil
}

func extractValidation(text string) validationResult {
	// Try to find JSON in the response
	for i := range len(text) {
		if text[i] == '{' {
			for j := len(text) - 1; j > i; j-- {
				if text[j] == '}' {
					var vr validationResult
					if err := json.Unmarshal([]byte(text[i:j+1]), &vr); err == nil {
						return vr
					}
				}
			}
		}
	}
	return validationResult{Pass: true}
}

// --- Summarize ---

func (s *Summarizer) Summarize(ctx context.Context, story domain.Story, content domain.FetchedContent) (domain.Summary, error) {
	sess, err := s.sessvc.Create(ctx, &session.CreateRequest{
		AppName: "summarizator",
		UserID:  "system",
	})
	if err != nil {
		return domain.Summary{}, fmt.Errorf("create session: %w", err)
	}

	userMsg := userMessage(story, content)

	input := genai.NewContentFromText(userMsg, genai.RoleUser)
	sessionID := sess.Session.ID()

	const maxAttempts = 2
	for attempt := range maxAttempts {
		finalText, limitHit := s.runAgent(ctx, story.ExternalID, sessionID, input)

		if finalText == "" && limitHit {
			s.logger.Info("tool call limit hit with no text, requesting summary without tools", "story", story.ExternalID)
			input = genai.NewContentFromText("You have already gathered enough information. Now write the summary based on what you found. Do NOT use any tools.", genai.RoleUser)
			finalText, _ = s.runAgent(ctx, story.ExternalID, sessionID, input)
		}

		if hasLeakedTokens(finalText) || hasForeignScript(finalText) {
			s.logger.Warn("dirty output detected (leaked tokens or foreign script), retrying", "story", story.ExternalID)
			input = genai.NewContentFromText(fmt.Sprintf("Your previous response contained raw tool-call tokens or characters from another script (e.g. Chinese/Japanese/Korean). Rewrite the summary as clean plain text in %s only — no special tokens, no markup, and absolutely no CJK or other non-Cyrillic/non-Latin characters.", s.language), genai.RoleUser)
			finalText, _ = s.runAgent(ctx, story.ExternalID, sessionID, input)
		}

		if finalText == "" || hasLeakedTokens(finalText) || hasForeignScript(finalText) {
			if attempt < maxAttempts-1 {
				input = genai.NewContentFromText("Your previous response was unusable (empty, leaked tokens, or foreign-script characters). Please produce the summary now as clean plain text.", genai.RoleUser)
				continue
			}
			// Leaked tokens or CJK contamination that survive the retry are unsafe
			// to publish to a public channel — drop the story rather than ship garbage.
			return domain.Summary{}, fmt.Errorf("agent produced unusable output (empty/leaked/foreign-script) for story %s", story.ExternalID)
		}

		vr, err := s.validate(ctx, finalText)
		if err != nil {
			s.logger.Warn("validation failed, using summary as-is", "story", story.ExternalID, "err", err)
			return s.buildSummary(story, finalText), nil
		}

		// Deterministic backstop: even if the judge passes, never ship
		// "the discussion is empty / N comments" filler.
		if vr.Pass && hasEmptyDiscussionFiller(finalText) {
			s.logger.Info("empty-discussion filler detected, overriding judge to fail", "story", story.ExternalID)
			vr = &validationResult{Pass: false, Feedback: `Remove any mention that the HN discussion is empty, sparse, or just started, and any low/zero comment-count remark (e.g. "обсуждение только началось", "комментариев 0"). Omit the discussion section entirely instead of describing its absence.`}
		}

		if vr.Pass {
			s.logger.Info("summary passed validation", "story", story.ExternalID)
			return s.buildSummary(story, finalText), nil
		}

		s.logger.Info("summary failed validation, requesting fix", "story", story.ExternalID, "feedback", vr.Feedback)

		if attempt < maxAttempts-1 {
			input = genai.NewContentFromText(
				fmt.Sprintf("Your summary has issues that need fixing:\n%s\n\nPlease rewrite the summary fixing these issues. Keep all the same information but fix the format.", vr.Feedback),
				genai.RoleUser,
			)
			continue
		}

		// Last attempt failed validation — use it anyway
		s.logger.Warn("summary still fails validation after retry, using as-is", "story", story.ExternalID)
		return s.buildSummary(story, finalText), nil
	}

	return domain.Summary{}, fmt.Errorf("agent produced no output for story %s", story.ExternalID)
}

// repoBrief is what the summarizer is told when the link is a GitHub
// repository. Written from a README alone, a summary retells the pitch: the
// Strata post put "GPU от 8 ГБ VRAM" where the README says 12 GB or more,
// and presented the author's speed figures as facts.
const repoBrief = `The link is a GitHub repository, not an article. The material below is a dossier the service read
from the GitHub API: the repository's record, its README, docs, releases, commits, most discussed issues and file
tree. Review the repository; do not retell its README.

Before writing, open 1-3 files with read_repo_file that the headline claim rests on: a benchmark result, the core
source file, the doc the README points to for "how it works". The FILE TREE at the end of the dossier lists what
exists. Then cover, in this order of importance:
1. HOW IT WORKS: the mechanism as the code and docs show it (languages, main components, what it is built on), and
   what is actually new.
2. CLAIMS vs EVIDENCE: for each headline claim (speed, memory, supported hardware, model sizes, compatibility) say
   what backs it: a benchmark file or test in the repository, or only the README. A claim nothing in the repository
   backs is the author's («по заявлению автора»), never a verified fact.
3. MATURITY: age (created, last push), stars and forks, how often it ships, how many contributors and how much of
   the code is one person's, license; what the most discussed issues say breaks, if anything.
4. REQUIREMENTS AND LIMITS exactly as the repository states them (hardware, OS, sizes, quantization): copy a figure
   with its unit and scope, never round, widen or generalise it.
The TL;DR is the post's teaser: what the project does and what makes it notable, in plain words. Language shares,
star counts, release numbers and benchmark tables belong in the bullets, not there.
A repository's summary may run to ~330 words (hard cap 380).`

// userMessage is the turn that hands the agent the story.
func userMessage(story domain.Story, content domain.FetchedContent) string {
	if content.Repo != "" {
		return fmt.Sprintf("Review this GitHub repository and its HN discussion.\n\n%s\n\nTitle: %s\nRepository: %s (%s)\nDiscussion URL: %s\n\nRepository dossier:\n%s\n\nHackerNews comments:\n%s",
			repoBrief, story.Title, content.Repo, story.URL, story.DiscussURL, content.ArticleText, content.Comments)
	}
	return fmt.Sprintf("Summarize this article and its HN discussion.\n\nTitle: %s\nArticle URL: %s\nDiscussion URL: %s\n\nArticle content:\n%s\n\nHackerNews comments:\n%s",
		story.Title, story.URL, story.DiscussURL, content.ArticleText, content.Comments)
}

func (s *Summarizer) runAgent(ctx context.Context, storyID, sessionID string, input *genai.Content) (string, bool) {
	var finalText string
	var toolCalls int
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for event, err := range s.runner.Run(runCtx, "system", sessionID, input, agent.RunConfig{}) {
		if err != nil {
			s.logger.Warn("agent event error", "story", storyID, "err", err)
			continue
		}
		if event.Content != nil {
			for _, part := range event.Content.Parts {
				if part.Text != "" && !part.Thought {
					finalText = part.Text
				}
				if part.FunctionCall != nil {
					toolCalls++
					s.logger.Info("agent tool call", "story", storyID, "tool", part.FunctionCall.Name, "count", toolCalls)
					if toolCalls >= s.maxToolCalls {
						s.logger.Warn("tool call limit reached, stopping agent", "story", storyID, "limit", s.maxToolCalls)
						cancel()
						return finalText, true
					}
				}
			}
		}
	}
	return finalText, false
}

func hasLeakedTokens(text string) bool {
	return strings.Contains(text, "<|tool_call") || strings.Contains(text, "<|tool_calls_section")
}

// hasForeignScript flags CJK contamination. Shared with the digest generator.
func hasForeignScript(text string) bool { return textguard.HasForeignScript(text) }

// emptyDiscussionRe matches meta-commentary about the HN discussion being
// empty / sparse / just-started or having few / zero comments — filler the
// channel must never publish. Triggers a rewrite, not a drop.
var emptyDiscussionRe = regexp.MustCompile(`(?i)(` +
	`обсужден\p{L}*\s+(только|едва|лишь|пока)\s+(началось|начал\p{L}*|набира\p{L}*)|` +
	`обсужден\p{L}*\s+(ещё|еще)\s+не\s+начал\p{L}*|` +
	`обсужден\p{L}*\s+(отсутств\p{L}*|скудн\p{L}*|минимальн\p{L}*|пуст\p{L}*)|` +
	`коммент\p{L}*[-\s:—]*(0|ноль|нет|отсутств\p{L}*)|` +
	`(0|ноль|нет|мало|немного)\s+коммент\p{L}*|` +
	`без\s+коммент\p{L}*|` +
	`коммент\p{L}*\s+(пока\s+)?(нет|мало|немного|отсутств\p{L}*|минимальн\p{L}*)` +
	`)`)

func hasEmptyDiscussionFiller(text string) bool {
	return emptyDiscussionRe.MatchString(text)
}

var tagLineRe = regexp.MustCompile(`(?i)(?:^|\n)\s*[Тт]еги:\s*(#\S+(?:\s+#\S+)*)`)
var singleTagRe = regexp.MustCompile(`#\S+`)

func extractTags(text string) (cleanText string, tags []string) {
	m := tagLineRe.FindStringIndex(text)
	if m == nil {
		return text, nil
	}
	tagStr := text[m[0]:m[1]]
	tags = singleTagRe.FindAllString(tagStr, -1)
	cleanText = strings.TrimSpace(text[:m[0]] + text[m[1]:])
	return cleanText, tags
}

func (s *Summarizer) buildSummary(story domain.Story, text string) domain.Summary {
	text = stripBeforeHorizontalRule(text)
	text = stripLeadingReasoning(text)
	cleanText, tags := extractTags(text)
	return domain.Summary{
		StoryID:     story.ExternalID,
		SourceName:  story.SourceName,
		Title:       story.Title,
		ArticleURL:  story.URL,
		DiscussURL:  story.DiscussURL,
		Text:        cleanText,
		Tags:        tags,
		Score:       story.Score,
		NumComments: story.NumComments,
		GeneratedAt: time.Now(),
	}
}

// leadingReasoningTriggers are phrases that strongly signal a reasoning monologue
// rather than actual summary content. If the response starts with one of these
// AND the paragraph ends at a blank line, we drop the paragraph. We avoid
// dropping when there's no blank line — that would risk eating the only summary
// text we have. The validator-retry loop deals with edge cases.
var leadingReasoningTriggers = []string{
	// English
	"Let me ", "Let's ", "I'll ", "I will ", "I need to ", "I want to ", "I have ",
	"Actually,", "Wait,", "Hmm,", "OK,", "Okay,", "Now I ", "Now that ",
	"To avoid confusion", "To fix this", "Note that I", "Note: I",
	// Russian — first-person + reasoning openers
	"Теперь у меня", "У меня достаточно", "Сейчас у меня",
	"Итак,", "Хорошо,", "Ладно,",
	"Я составлю", "Я опускаю", "Я считаю", "Я думаю", "Я сделаю", "Я буду",
	"Перед тем как", "Сначала я ", "Давай я ", "Дай мне ",
}

func stripLeadingReasoning(text string) string {
	for {
		trimmed := strings.TrimLeft(text, " \n\r\t")
		matched := ""
		for _, t := range leadingReasoningTriggers {
			if strings.HasPrefix(trimmed, t) {
				matched = t
				break
			}
		}
		if matched == "" {
			return text
		}
		// Only strip when we can clearly delimit a paragraph (blank line),
		// otherwise we risk eating the only content present.
		idx := strings.Index(trimmed, "\n\n")
		if idx == -1 {
			return text
		}
		text = trimmed[idx+2:]
	}
}

// horizontalRuleRE matches a standalone "---", "———", "***" or "___" line —
// the markdown horizontal rule. The prompt forbids these in the visible
// output, so if one appears it's almost certainly a "scaffolding above, real
// summary below" separator. We take everything after the LAST such line.
var horizontalRuleRE = regexp.MustCompile(`(?m)^[ \t]*(?:-{3,}|—{3,}|_{3,}|\*{3,})[ \t]*$`)

func stripBeforeHorizontalRule(text string) string {
	locs := horizontalRuleRE.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return text
	}
	last := locs[len(locs)-1]
	return strings.TrimSpace(text[last[1]:])
}
