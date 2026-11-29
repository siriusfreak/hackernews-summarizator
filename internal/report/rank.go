package report

import (
	"slices"
	"sort"

	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

// order sorts the stories into report order and sets their Section: first
// what several sources brought, then each source section in turn; within a
// section more sources first, then heat.
func order(stories []domain.Summary, infos map[string]source.Info) {
	rank := map[string]int{source.SectionMulti: 0}
	for i, s := range source.Sections {
		rank[s] = i + 1
	}
	type keyed struct {
		s      domain.Summary
		places int
		heat   float64
	}
	ks := make([]keyed, len(stories))
	for i, s := range stories {
		k := keyed{s: s, places: sourcesOf(s), heat: heatOf(s, infos)}
		k.s.Section = infos[s.SourceName].Section
		if _, ok := rank[k.s.Section]; !ok {
			k.s.Section = source.SectionDiscussed
		}
		if k.places > 1 {
			k.s.Section = source.SectionMulti
		}
		ks[i] = k
	}
	sort.SliceStable(ks, func(i, j int) bool {
		a, b := ks[i], ks[j]
		if ra, rb := rank[a.s.Section], rank[b.s.Section]; ra != rb {
			return ra < rb
		}
		if a.places != b.places {
			return a.places > b.places
		}
		return a.heat > b.heat
	})
	for i, k := range ks {
		stories[i] = k.s
	}
}

// sourcesOf counts the distinct sources that brought the story.
func sourcesOf(s domain.Summary) int {
	seen := []string{s.SourceName}
	for _, d := range s.Discussions {
		if !slices.Contains(seen, d.Source) {
			seen = append(seen, d.Source)
		}
	}
	return len(seen)
}

// heatOf adds up how hot the story is in each place, each against what is
// typical there (Info.Ref); a place without votes counts 1.
func heatOf(s domain.Summary, infos map[string]source.Info) float64 {
	h := heat(s.Score, s.NumComments, infos[s.SourceName].Ref)
	for _, d := range s.Discussions {
		h += heat(d.Score, d.NumComments, infos[d.Source].Ref)
	}
	return h
}

func heat(score, comments, ref int) float64 {
	if ref <= 0 {
		return 1
	}
	return float64(score+2*comments) / float64(ref)
}
