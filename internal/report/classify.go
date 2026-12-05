package report

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/source"
)

// Classification is the classifier's answer, by index of the stories:
// Sections is each story's section (a story missing from it goes to its
// source's section), SameAs names an earlier story about the same event.
type Classification struct {
	Sections map[int]string
	SameAs   map[int]int
}

// Classifier puts each story into a report section by what it is about and
// finds the stories that tell the same news.
type Classifier interface {
	Classify(ctx context.Context, stories []domain.Summary) (Classification, error)
}

const (
	classifyBatch   = 200
	classifyTimeout = 2 * time.Minute
)

// LLMClassifier asks the model once per batch of stories, with the answer
// held to a JSON schema.
type LLMClassifier struct {
	llm    adkmodel.LLM
	labels map[string]string // source name -> label, as context for the model
}

func NewLLMClassifier(llm adkmodel.LLM, labels map[string]string) *LLMClassifier {
	return &LLMClassifier{llm: llm, labels: labels}
}

var classifySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"items": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n":       map[string]any{"type": "integer"},
					"section": map[string]any{"type": "string", "enum": source.Sections},
					"same_as": map[string]any{"type": "integer"},
				},
				"required":             []string{"n", "section", "same_as"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"items"},
	"additionalProperties": false,
}

// Classify asks in batches of classifyBatch; stories about one event in
// different batches stay apart.
func (c *LLMClassifier) Classify(ctx context.Context, stories []domain.Summary) (Classification, error) {
	out := Classification{Sections: map[int]string{}, SameAs: map[int]int{}}
	for start := 0; start < len(stories); start += classifyBatch {
		end := min(start+classifyBatch, len(stories))
		got, err := c.batch(ctx, stories[start:end])
		if err != nil {
			return out, err
		}
		for i, sec := range got.Sections {
			out.Sections[start+i] = sec
		}
		for i, j := range got.SameAs {
			out.SameAs[start+i] = start + j
		}
	}
	return out, nil
}

func (c *LLMClassifier) batch(ctx context.Context, stories []domain.Summary) (Classification, error) {
	ctx, cancel := context.WithTimeout(ctx, classifyTimeout)
	defer cancel()
	var b strings.Builder
	b.WriteString("Разложи материалы технической ленты по разделам по их смыслу — по тому, о чём материал, а не по тому, где он опубликован. Каждому материалу ровно один раздел.\n\nРазделы:\n")
	for _, s := range source.Sections {
		fmt.Fprintf(&b, "- %s: %s\n", s, source.SectionMeaning[s])
	}
	b.WriteString("\nЕсли подходят несколько, выбери главный предмет материала. Уязвимость в AI-продукте — security; научная статья про модели — research; релиз AI-инструмента — releases; эссе о программировании — longreads, если оно ценно как текст, а не как совет. Каждый раздел используй, только когда материал действительно о нём; world — для того, что не подошло никуда.\n\nМатериалы:\n")
	for i, s := range stories {
		label := c.labels[s.SourceName]
		if label == "" {
			label = s.SourceName
		}
		fmt.Fprintf(&b, "%d. [%s] %s — %s\n", i+1, label, s.Title, telegram.Teaser(s.Text, 300))
	}
	b.WriteString("\nЕщё найди повторы: если материал рассказывает о том же событии, что и материал с меньшим номером (тот же релиз, та же сделка, тот же инцидент, одна новость в разных изданиях или в блоге самой компании), поставь same_as = номер того материала, иначе same_as = 0. Отклик, разбор, ответ или следствие того же события — тоже повтор: анонс модели и её независимый обзор, публикация исследования и ответы авторов на вопросы о нём, уязвимость и рекомендация разработчика из-за неё. Просто общая тема — не повтор: две разные статьи про Rust или про постквантовую криптографию вообще.\n\nОтветь JSON: {\"items\": [{\"n\": номер, \"section\": раздел, \"same_as\": номер или 0}, ...]} для всех материалов.")

	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText(b.String(), genai.RoleUser)},
		Config:   &genai.GenerateContentConfig{ResponseMIMEType: "application/json", ResponseJsonSchema: classifySchema},
	}
	var text string
	for resp, err := range c.llm.GenerateContent(ctx, req, false) {
		if err != nil {
			return Classification{}, fmt.Errorf("classify: %w", err)
		}
		if resp == nil || resp.Content == nil {
			continue
		}
		for _, p := range resp.Content.Parts {
			if p != nil && p.Text != "" && !p.Thought {
				text = p.Text
			}
		}
	}
	return parseClassification(text, len(stories))
}

// parseClassification reads the model's answer: 1-based numbers back to
// indexes; unknown numbers and sections are dropped, and so is a same_as that
// does not point at an earlier story. A code fence around the JSON (a model
// without structured output) is tolerated.
func parseClassification(text string, n int) (Classification, error) {
	text = strings.TrimSpace(text)
	if i := strings.Index(text, "{"); i > 0 {
		text = text[i:]
	}
	if i := strings.LastIndex(text, "}"); i >= 0 {
		text = text[:i+1]
	}
	var resp struct {
		Items []struct {
			N       int    `json:"n"`
			Section string `json:"section"`
			SameAs  int    `json:"same_as"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		return Classification{}, fmt.Errorf("classify: %w", err)
	}
	out := Classification{Sections: map[int]string{}, SameAs: map[int]int{}}
	for _, it := range resp.Items {
		if it.N < 1 || it.N > n {
			continue
		}
		if slices.Contains(source.Sections, it.Section) {
			out.Sections[it.N-1] = it.Section
		}
		if it.SameAs >= 1 && it.SameAs < it.N {
			out.SameAs[it.N-1] = it.SameAs - 1
		}
	}
	return out, nil
}
