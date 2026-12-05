package report

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

// The episode of a report is a short roundup: a few sections, a few stories
// each, whatever the report's length. Each section of the material is one
// part of the episode (12 to 15 lines), so these caps keep it near ten
// minutes.
const (
	podcastSections          = 5
	podcastStoriesPerSection = 3
	podcastStoryRunes        = 1400
)

// DigestSaver stores the episode's material (the Postgres store).
type DigestSaver interface {
	SaveDigest(ctx context.Context, d domain.Digest) (int64, error)
	SetDigestAnnouncement(ctx context.Context, digestID, messageID int64) error
}

// PodcastWith gives every report an episode: its material is saved as a
// digest of kind report, its announcement is the report's first post (the
// episode replies there), and notify wakes the podcast worker. siteBaseURL
// makes the material's page, which the episode's caption links.
func (r *Reporter) PodcastWith(st DigestSaver, notify func(), siteBaseURL string) {
	r.digests, r.notify, r.siteBaseURL = st, notify, strings.TrimRight(siteBaseURL, "/")
}

// savePodcast stores the material of the report posted as first; a failure
// only costs the episode.
func (r *Reporter) savePodcast(ctx context.Context, now time.Time, stories []domain.Summary, first int64) {
	if r.digests == nil || first == 0 {
		return
	}
	local := now.In(r.loc)
	d := domain.Digest{
		Kind:        domain.DigestReport,
		Title:       fmt.Sprintf("Сводка ленты · %d %s, %s", local.Day(), monthsGenitive[local.Month()-1], local.Format("15:04")),
		Article:     PodcastMaterial(stories),
		PeriodStart: now.Add(-6 * time.Hour),
		PeriodEnd:   now,
	}
	if d.Article == "" {
		return
	}
	var id int64
	var err error
	for try := 0; try < 3; try++ {
		d.Slug = "report-" + local.Format("2006-01-02-1504")
		if try > 0 {
			d.Slug += fmt.Sprintf("-%d", try+1)
		}
		d.URL = r.siteBaseURL + "/digests/" + d.Slug
		if id, err = r.digests.SaveDigest(ctx, d); err == nil || !isDuplicate(err) {
			break
		}
	}
	if err != nil {
		r.logger.Error("report: no podcast, its material was not saved", "err", err)
		return
	}
	if err := r.digests.SetDigestAnnouncement(ctx, id, first); err != nil {
		r.logger.Warn("report: podcast material saved without its post; the episode waits for the grace period", "digest_id", id, "err", err)
	}
	r.logger.Info("report: podcast queued", "digest_id", id, "slug", d.Slug, "reply_to", first)
	if r.notify != nil {
		r.notify()
	}
}

func isDuplicate(err error) bool {
	var e interface{ SQLState() string }
	return errors.As(err, &e) && e.SQLState() == "23505"
}

// PodcastMaterial writes the article the episode is made from: a line of
// intro, then for the largest sections (in report order) a "## " heading and
// their first stories (the report's best: more places, then heat) with
// their summaries.
func PodcastMaterial(stories []domain.Summary) string {
	bySection := map[string][]domain.Summary{}
	for _, s := range stories {
		if strings.TrimSpace(s.Text) != "" {
			bySection[s.Section] = append(bySection[s.Section], s)
		}
	}
	var picked []string
	for _, sec := range source.Sections {
		if len(bySection[sec]) > 0 {
			picked = append(picked, sec)
		}
	}
	rank := func(sec string) int {
		for i, s := range source.Sections {
			if s == sec {
				return i
			}
		}
		return len(source.Sections)
	}
	sort.SliceStable(picked, func(i, j int) bool { return len(bySection[picked[i]]) > len(bySection[picked[j]]) })
	if len(picked) > podcastSections {
		picked = picked[:podcastSections]
	}
	sort.SliceStable(picked, func(i, j int) bool { return rank(picked[i]) < rank(picked[j]) })
	if len(picked) == 0 {
		return ""
	}

	var b strings.Builder
	var names []string
	for _, sec := range picked {
		names = append(names, plainTitle(sec))
	}
	fmt.Fprintf(&b, "Короткая сводка ленты: %d %s за последние часы. В выпуске темы: %s.\n",
		len(stories), ruStories(len(stories)), strings.Join(names, ", "))
	for _, sec := range picked {
		fmt.Fprintf(&b, "\n## %s\n", plainTitle(sec))
		list := bySection[sec]
		if len(list) > podcastStoriesPerSection {
			list = list[:podcastStoriesPerSection]
		}
		for _, s := range list {
			fmt.Fprintf(&b, "\n**%s**\n%s\n", strings.TrimSpace(s.Title), clip(stripTLDR(s.Text), podcastStoryRunes))
			for _, r := range s.Related {
				fmt.Fprintf(&b, "Об этом же: %s — %s\n", strings.TrimSpace(r.Title), clip(stripTLDR(r.Text), podcastStoryRunes/3))
			}
		}
	}
	return b.String()
}

// plainTitle is a section's heading without its emoji: the hosts say it.
func plainTitle(sec string) string {
	t := source.SectionTitles[sec]
	if i := strings.IndexByte(t, ' '); i > 0 {
		t = t[i+1:]
	}
	return t
}

func stripTLDR(text string) string {
	t := strings.TrimSpace(text)
	if len(t) >= 5 && strings.EqualFold(t[:5], "TL;DR") {
		t = strings.TrimSpace(strings.TrimLeft(t[5:], " :—-"))
	}
	return t
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n])
	if i := strings.LastIndexAny(cut, ".!?\n"); i > n/2 {
		cut = cut[:i+1]
	}
	return strings.TrimSpace(cut) + " …"
}

func ruStories(n int) string {
	n10, n100 := n%10, n%100
	switch {
	case n10 == 1 && n100 != 11:
		return "история"
	case n10 >= 2 && n10 <= 4 && (n100 < 12 || n100 > 14):
		return "истории"
	}
	return "историй"
}
