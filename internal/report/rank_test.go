package report

import (
	"testing"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

func TestOrderSectionsSourcesHeat(t *testing.T) {
	infos := map[string]source.Info{
		"hackernews": {Section: source.SectionDiscussed, Ref: 400},
		"lobsters":   {Section: source.SectionDiscussed, Ref: 60},
		"simonw":     {Section: source.SectionBlogs},
		"rel-k8s":    {Section: source.SectionReleases},
		"opennet":    {Section: source.SectionRu},
	}
	stories := []domain.Summary{
		{StoryID: "ru", SourceName: "opennet"},
		{StoryID: "rel", SourceName: "rel-k8s"},
		{StoryID: "hn-warm", SourceName: "hackernews", Score: 200},
		{StoryID: "lob-hot", SourceName: "lobsters", Score: 90}, // 1.5 against 0.5
		{StoryID: "blog-on-hn", SourceName: "simonw", Discussions: []domain.Discussion{{Source: "hackernews", Score: 100}}},
		{StoryID: "triple", SourceName: "hackernews", Score: 10, Discussions: []domain.Discussion{
			{Source: "lobsters"}, {Source: "simonw"}}},
		{StoryID: "unknown", SourceName: "who"},
	}
	order(stories, infos)
	var got []string
	for _, s := range stories {
		got = append(got, s.StoryID+":"+s.Section)
	}
	want := []string{"triple:multi", "blog-on-hn:multi", "lob-hot:discussed", "unknown:discussed",
		"hn-warm:discussed", "rel:releases", "ru:ru"} // no votes = an average story (heat 1)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v\nwant    %v", got, want)
		}
	}
}
