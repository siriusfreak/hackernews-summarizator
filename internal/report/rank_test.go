package report

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"

	adkmodel "google.golang.org/adk/model"
	"google.golang.org/genai"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

func TestOrderByMeaningPlacesHeat(t *testing.T) {
	infos := map[string]source.Info{
		"hackernews": {Section: source.SectionWorld, Ref: 400},
		"lobsters":   {Section: source.SectionWorld, Ref: 60},
		"simonw":     {Section: source.SectionAI},
		"rel-k8s":    {Section: source.SectionReleases},
	}
	stories := []domain.Summary{
		{StoryID: "rel", SourceName: "rel-k8s"},                    // 0: unclassified -> its source's
		{StoryID: "hn-warm", SourceName: "hackernews", Score: 200}, // 1: ai
		{StoryID: "lob-hot", SourceName: "lobsters", Score: 90},    // 2: ai, hotter
		{StoryID: "triple", SourceName: "hackernews", Score: 10, // 3: ai, three places
			Discussions: []domain.Discussion{{Source: "lobsters"}, {Source: "simonw"}}},
		{StoryID: "sec", SourceName: "simonw"}, // 4: security, though an AI blog
		{StoryID: "bad", SourceName: "nobody"}, // 5: an invalid answer, unknown source
	}
	order(stories, map[int]string{1: "ai", 2: "ai", 3: "ai", 4: "security", 5: "nonsense"}, infos)
	var got []string
	for _, s := range stories {
		got = append(got, s.StoryID+":"+s.Section)
	}
	want := []string{"triple:ai", "lob-hot:ai", "hn-warm:ai", "sec:security", "rel:releases", "bad:world"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v\nwant    %v", got, want)
		}
	}
	if stories[0].Places != 3 || stories[1].Places != 1 {
		t.Errorf("places = %d, %d", stories[0].Places, stories[1].Places)
	}
}

// scripted is a model that answers with text, or fails.
type scripted struct {
	text   string
	err    error
	prompt string
}

func (m *scripted) Name() string { return "scripted" }
func (m *scripted) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	m.prompt = req.Contents[0].Parts[0].Text
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if m.err != nil {
			yield(nil, m.err)
			return
		}
		yield(&adkmodel.LLMResponse{Content: genai.NewContentFromText(m.text, genai.RoleModel)}, nil)
	}
}

func TestLLMClassifier(t *testing.T) {
	m := &scripted{text: "```json\n{\"items\":[{\"n\":1,\"section\":\"ai\",\"same_as\":0},{\"n\":2,\"section\":\"poetry\",\"same_as\":1},{\"n\":3,\"section\":\"dev\",\"same_as\":3},{\"n\":9,\"section\":\"dev\"}]}\n```"}
	c := NewLLMClassifier(m, map[string]string{"hackernews": "HN"})
	got, err := c.Classify(context.Background(), []domain.Summary{
		{SourceName: "hackernews", Title: "Claude 6", Text: "TL;DR: Новая модель."},
		{SourceName: "x", Title: "Other"},
		{SourceName: "x", Title: "Third"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sections) != 2 || got.Sections[0] != "ai" || got.Sections[2] != "dev" {
		t.Errorf("sections %v, want 0 in ai and 2 in dev", got.Sections)
	}
	if len(got.SameAs) != 1 || got.SameAs[1] != 0 {
		t.Errorf("same_as %v, want 1 -> 0 only (a story cannot repeat itself)", got.SameAs)
	}
	for _, want := range []string{"1. [HN] Claude 6 — Новая модель.", "- research:", "по их смыслу"} {
		if !strings.Contains(m.prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, m.prompt)
		}
	}
}

func TestRunFallsBackWhenClassifierFails(t *testing.T) {
	st := &fakeStore{queue: stories("1")}
	r := newReporter(st, &fakePub{})
	r.ClassifyWith(NewLLMClassifier(&scripted{err: errors.New("overloaded")}, nil))
	if err := r.Run(context.Background(), testNow); err != nil {
		t.Fatalf("a failed classification must not stop the report: %v", err)
	}
	if len(st.posted) != 1 {
		t.Error("not posted")
	}
}

func TestMergeFoldsOneEvent(t *testing.T) {
	infos := map[string]source.Info{"hackernews": {Ref: 100}}
	ss := []domain.Summary{
		{StoryID: "a", SourceName: "hackernews", Score: 10},  // 0
		{StoryID: "b", SourceName: "hackernews", Score: 300}, // 1: same as 0, hotter: leads
		{StoryID: "c", SourceName: "trailofbits"},            // 2
		{StoryID: "d", SourceName: "lobsters"},               // 3: same as 1 -> 0
	}
	got, secs := merge(ss, Classification{
		Sections: map[int]string{0: "security", 1: "ai", 2: "dev"},
		SameAs:   map[int]int{1: 0, 3: 1},
	}, infos)
	if len(got) != 2 || got[0].StoryID != "b" || len(got[0].Related) != 2 || got[1].StoryID != "c" {
		t.Fatalf("merged = %+v", got)
	}
	if secs[0] != "security" || secs[1] != "dev" {
		t.Errorf("sections = %v; a group takes its first story's", secs)
	}
	if sourcesOf(got[0]) != 3 {
		t.Errorf("places = %d, want 3", sourcesOf(got[0]))
	}
	got[0].ReportPos = 4
	all := withRelated(got[:1])
	if len(all) != 3 || all[1].ReportPos != 4 || all[2].ReportPos != 4 {
		t.Errorf("withRelated = %+v", all)
	}
}

type fixedClassifier struct{ c Classification }

func (f fixedClassifier) Classify(context.Context, []domain.Summary) (Classification, error) {
	return f.c, nil
}

func TestRunRecordsFoldedStories(t *testing.T) {
	st := &fakeStore{queue: stories("1", "2", "3")}
	pub := &fakePub{}
	r := newReporter(st, pub)
	r.ClassifyWith(fixedClassifier{Classification{SameAs: map[int]int{2: 0}}})
	if err := r.Run(context.Background(), testNow); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range st.posted {
		n += len(p)
	}
	if n != 3 || len(st.requeued) != 0 {
		t.Errorf("recorded %d stories, requeued %v; a folded story is posted too", n, st.requeued)
	}
	if !strings.Contains(pub.header, "2 новые истории") {
		t.Errorf("header %q counts items, not stories", pub.header)
	}
}
