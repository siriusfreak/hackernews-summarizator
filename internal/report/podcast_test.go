package report

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/podcast"
)

func TestPodcastMaterialPicksLargestSectionsInOrder(t *testing.T) {
	var ss []domain.Summary
	add := func(sec string, n int) {
		for i := 0; i < n; i++ {
			ss = append(ss, domain.Summary{Section: sec, Title: fmt.Sprintf("%s-%d", sec, i), Text: "TL;DR: Мысль " + sec + ".\n\n- деталь"})
		}
	}
	add("ai", 5)
	add("research", 1)
	add("dev", 4)
	add("infra", 2)
	add("security", 2)
	add("games", 3)
	add("world", 2)
	m := PodcastMaterial(ss)

	parts := splitHeadings(m)
	want := []string{"AI: модели и компании", "Разработка", "Инфраструктура", "Безопасность", "Игры и ретро"}
	if strings.Join(parts, "|") != strings.Join(want, "|") {
		t.Fatalf("sections = %v, want %v\n%s", parts, want, m)
	}
	if strings.Count(m, "**ai-") != 3 || strings.Contains(m, "TL;DR") || !strings.Contains(m, "**ai-0**\nМысль ai.") {
		t.Errorf("stories:\n%s", m)
	}
	if !strings.HasPrefix(m, "Короткая сводка ленты: 19 историй") {
		t.Errorf("intro: %q", strings.SplitN(m, "\n", 2)[0])
	}
}

func splitHeadings(m string) []string {
	var out []string
	for _, l := range strings.Split(m, "\n") {
		if h, ok := strings.CutPrefix(l, "## "); ok {
			out = append(out, h)
		}
	}
	return out
}

type fakeSaver struct {
	saved     []domain.Digest
	announced map[int64]int64
	dupes     int
}

type dupErr struct{}

func (dupErr) Error() string    { return "duplicate" }
func (dupErr) SQLState() string { return "23505" }

func (f *fakeSaver) SaveDigest(_ context.Context, d domain.Digest) (int64, error) {
	if f.dupes > 0 {
		f.dupes--
		return 0, dupErr{}
	}
	f.saved = append(f.saved, d)
	return int64(len(f.saved)), nil
}
func (f *fakeSaver) SetDigestAnnouncement(_ context.Context, id, msg int64) error {
	if f.announced == nil {
		f.announced = map[int64]int64{}
	}
	f.announced[id] = msg
	return nil
}

func TestRunQueuesTheEpisode(t *testing.T) {
	q := stories("1", "2", "3")
	for i := range q {
		q[i].Text = "TL;DR: x"
	}
	st := &fakeStore{queue: q}
	saver := &fakeSaver{dupes: 1}
	woke := 0
	r := newReporter(st, &fakePub{})
	r.PodcastWith(saver, func() { woke++ }, "https://digest.example/")
	if err := r.Run(context.Background(), testNow); err != nil {
		t.Fatal(err)
	}
	if len(saver.saved) != 1 || woke != 1 {
		t.Fatalf("saved %d, woke %d", len(saver.saved), woke)
	}
	d := saver.saved[0]
	if d.Kind != domain.DigestReport || d.Slug != "report-2026-11-29-1300-2" || d.URL != "https://digest.example/digests/"+d.Slug ||
		d.Title != "Сводка ленты · 29 ноября, 13:00" {
		t.Errorf("digest = %+v", d)
	}
	if saver.announced[1] != 10 {
		t.Errorf("announcement = %v, want the first post (10)", saver.announced)
	}
}

func TestNoEpisodeWhenNothingWasPosted(t *testing.T) {
	saver := &fakeSaver{}
	r := newReporter(&fakeStore{queue: stories("1")}, &fakePub{failAt: 1})
	r.PodcastWith(saver, nil, "")
	_ = r.Run(context.Background(), testNow)
	if len(saver.saved) != 0 {
		t.Error("an episode for a report that never went out")
	}
	_ = errors.New
}

func TestReportFraming(t *testing.T) {
	f := podcast.FramingFor(domain.DigestReport)
	if f.Label == "" || f.OpeningSetup == "" || f.CaptionLink != "Материалы выпуска →" {
		t.Errorf("framing = %+v", f)
	}
}
