package report

import (
	"slices"
	"sort"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

// order sorts the stories into report order and sets their Section and
// Places: sections in source.Sections order, a story in the section the
// classifier chose (its source's otherwise); within a section what more
// sources brought first, then heat.
func order(stories []domain.Summary, sections map[int]string, infos map[string]source.Info) {
	rank := map[string]int{}
	for i, s := range source.Sections {
		rank[s] = i
	}
	type keyed struct {
		s    domain.Summary
		heat float64
	}
	ks := make([]keyed, len(stories))
	for i, s := range stories {
		s.Places = sourcesOf(s)
		s.Section = sections[i]
		if _, ok := rank[s.Section]; !ok {
			s.Section = infos[s.SourceName].Section
		}
		if _, ok := rank[s.Section]; !ok {
			s.Section = source.SectionWorld
		}
		ks[i] = keyed{s: s, heat: heatOf(s, infos)}
	}
	sort.SliceStable(ks, func(i, j int) bool {
		a, b := ks[i], ks[j]
		if ra, rb := rank[a.s.Section], rank[b.s.Section]; ra != rb {
			return ra < rb
		}
		if a.s.Places != b.s.Places {
			return a.s.Places > b.s.Places
		}
		return a.heat > b.heat
	})
	for i, k := range ks {
		stories[i] = k.s
	}
}

// sourcesOf counts the places that brought the story: its distinct
// sources, and every related story as one more (another outlet's article is
// another place even on the same aggregator).
func sourcesOf(s domain.Summary) int {
	seen := []string{s.SourceName}
	for _, d := range s.Discussions {
		if !slices.Contains(seen, d.Source) {
			seen = append(seen, d.Source)
		}
	}
	return len(seen) + len(s.Related)
}

// heatOf adds up how hot the story is in each place, each against what is
// typical there (Info.Ref); a place without votes counts 1.
func heatOf(s domain.Summary, infos map[string]source.Info) float64 {
	h := heat(s.Score, s.NumComments, infos[s.SourceName].Ref)
	for _, d := range s.Discussions {
		h += heat(d.Score, d.NumComments, infos[d.Source].Ref)
	}
	for _, r := range s.Related {
		h += heatOf(r, infos)
	}
	return h
}

func heat(score, comments, ref int) float64 {
	if ref <= 0 {
		return 1
	}
	return float64(score+2*comments) / float64(ref)
}
