package telegraph

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRenderNodes(t *testing.T) {
	in := "Вступление.\n\n## Раздел\n\nАбзац с фактом.\n\n- первый пункт\n- второй пункт\n\n### Подраздел\n\nКонец."

	nodes := RenderNodes(in)

	data, err := json.Marshal(nodes)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(data)

	for _, want := range []string{`"tag":"h3"`, `"tag":"h4"`, `"tag":"ul"`, `"tag":"li"`, `"tag":"p"`} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered nodes missing %s\ngot: %s", want, got)
		}
	}

	// Bullets must be grouped into a single list, not one <ul> per item.
	if n := strings.Count(got, `"tag":"ul"`); n != 1 {
		t.Errorf("expected exactly 1 ul, got %d: %s", n, got)
	}
	if n := strings.Count(got, `"tag":"li"`); n != 2 {
		t.Errorf("expected 2 li, got %d", n)
	}
	// The "- " marker must not survive into the text.
	if strings.Contains(got, "- первый") {
		t.Errorf("bullet marker leaked into text: %s", got)
	}
}

func TestEscapedSizeCountsCyrillicAsSixBytes(t *testing.T) {
	lat := EscapedSize([]Node{NodeElement{Tag: "p", Children: []Node{strings.Repeat("a", 100)}}})
	cyr := EscapedSize([]Node{NodeElement{Tag: "p", Children: []Node{strings.Repeat("я", 100)}}})

	// Telegraph measures the \u-escaped form, so Cyrillic must cost ~6x Latin.
	if cyr < lat+400 {
		t.Errorf("Cyrillic should be far more expensive: lat=%d cyr=%d", lat, cyr)
	}
}

func TestSplitKeepsPagesWithinBudget(t *testing.T) {
	var nodes []Node
	for range 60 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{strings.Repeat("текст ", 200)}})
	}

	pages := Split(nodes, ContentBudget)

	if len(pages) < 2 {
		t.Fatalf("expected the article to be split, got %d page(s)", len(pages))
	}
	total := 0
	for i, p := range pages {
		if sz := EscapedSize(p); sz > ContentBudget {
			t.Errorf("page %d exceeds budget: %d > %d", i+1, sz, ContentBudget)
		}
		total += len(p)
	}
	if total != len(nodes) {
		t.Errorf("split lost nodes: got %d, want %d", total, len(nodes))
	}
}

func TestSplitDoesNotStrandHeadingAtPageEnd(t *testing.T) {
	var nodes []Node
	for range 30 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{strings.Repeat("текст ", 200)}})
	}
	// A heading placed deep enough that a greedy split would end a page on it.
	nodes = append(nodes, NodeElement{Tag: "h3", Children: []Node{"Заголовок"}})
	for range 30 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{strings.Repeat("текст ", 200)}})
	}

	for i, p := range Split(nodes, ContentBudget) {
		if len(p) > 0 && isHeading(p[len(p)-1]) {
			t.Errorf("page %d ends on a heading", i+1)
		}
	}
}

// Regression: pages filled to exactly ContentBudget had no room for the
// "continuation" link appended afterwards, so CreatePage's trim silently
// dropped it and the published parts ended up unlinked.
func TestSplitLeavesRoomForContinuationLink(t *testing.T) {
	var nodes []Node
	for range 80 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{strings.Repeat("текст ", 200)}})
	}

	pages := Split(nodes, ContentBudget-ContinuationReserve)
	if len(pages) < 2 {
		t.Fatalf("expected a split, got %d page(s)", len(pages))
	}

	link := ContinuationLink("Продолжение — часть 2 из 3 →", "https://telegra.ph/example-01-01")
	for i, p := range pages {
		withLink := append(append([]Node{}, p...), link...)
		if sz := EscapedSize(withLink); sz > ContentBudget {
			t.Errorf("page %d + continuation link exceeds budget: %d > %d", i+1, sz, ContentBudget)
		}
		if got := fitContent(withLink); len(got) != len(withLink) {
			t.Errorf("page %d: fitContent dropped the continuation link", i+1)
		}
	}
}

// Pages must own their backing arrays; otherwise appending a link to one page
// overwrites the first node of the next.
func TestSplitPagesDoNotShareBackingArray(t *testing.T) {
	var nodes []Node
	for i := range 80 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{strings.Repeat("текст ", 200) + string(rune('a'+i%26))}})
	}

	pages := Split(nodes, ContentBudget-ContinuationReserve)
	if len(pages) < 2 {
		t.Fatalf("expected a split, got %d page(s)", len(pages))
	}

	firstOfSecond := pages[1][0]
	_ = append(pages[0], ContinuationLink("x", "https://telegra.ph/y")...)

	if !reflect.DeepEqual(pages[1][0], firstOfSecond) {
		t.Error("appending to page 1 corrupted the first node of page 2")
	}
}

func TestSplitSinglePageWhenSmall(t *testing.T) {
	nodes := []Node{NodeElement{Tag: "p", Children: []Node{"коротко"}}}
	if got := Split(nodes, ContentBudget); len(got) != 1 {
		t.Errorf("expected 1 page, got %d", len(got))
	}
}

func TestFitContentDropsTailWhenTooLarge(t *testing.T) {
	big := strings.Repeat("а", 5000)
	var nodes []Node
	for range 40 {
		nodes = append(nodes, NodeElement{Tag: "p", Children: []Node{big}})
	}

	fitted := fitContent(nodes)

	if sz := EscapedSize(fitted); sz > ContentBudget {
		t.Errorf("fitted content still too large: %d bytes", sz)
	}
	if len(fitted) == 0 {
		t.Error("fitContent dropped everything")
	}
	if len(fitted) >= len(nodes) {
		t.Errorf("expected tail to be dropped, kept %d of %d", len(fitted), len(nodes))
	}
}

func TestLinkListSkipsEntriesWithoutURL(t *testing.T) {
	nodes := LinkList("Источники", []string{"A", "B"}, []string{"https://a.example", ""})
	data, _ := json.Marshal(nodes)
	got := string(data)

	if !strings.Contains(got, "https://a.example") {
		t.Errorf("missing valid link: %s", got)
	}
	if strings.Count(got, `"tag":"li"`) != 1 {
		t.Errorf("expected 1 li (entry without URL skipped): %s", got)
	}
}
