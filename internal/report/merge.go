package report

import (
	"hackernews-summarizator/internal/domain"
	"hackernews-summarizator/internal/source"
)

// merge folds the stories about one event (Classification.SameAs, followed
// to its first story) into one: the hottest of them leads, the others go to
// its Related. The section is the one the classifier gave the group's first
// story. It returns the merged stories and their sections by new index.
func merge(stories []domain.Summary, cls Classification, infos map[string]source.Info) ([]domain.Summary, map[int]string) {
	root := func(i int) int {
		for seen := 0; seen < len(stories); seen++ {
			j, ok := cls.SameAs[i]
			if !ok || j == i {
				break
			}
			i = j
		}
		return i
	}
	groups := map[int][]int{}
	var roots []int
	for i := range stories {
		r := root(i)
		if _, ok := groups[r]; !ok {
			roots = append(roots, r)
		}
		groups[r] = append(groups[r], i)
	}
	out := make([]domain.Summary, 0, len(roots))
	sections := map[int]string{}
	for _, r := range roots {
		members := groups[r]
		lead := members[0]
		for _, m := range members[1:] {
			if heatOf(stories[m], infos) > heatOf(stories[lead], infos) {
				lead = m
			}
		}
		s := stories[lead]
		for _, m := range members {
			if m != lead {
				s.Related = append(s.Related, stories[m])
			}
		}
		if sec, ok := cls.Sections[r]; ok {
			sections[len(out)] = sec
		} else if sec, ok := cls.Sections[lead]; ok {
			sections[len(out)] = sec
		}
		out = append(out, s)
	}
	return out, sections
}

// withRelated is the stories and every story folded into them, each related
// one under its lead's number: what a post holds for the store.
func withRelated(stories []domain.Summary) []domain.Summary {
	var out []domain.Summary
	for _, s := range stories {
		out = append(out, s)
		for _, r := range s.Related {
			r.ReportPos = s.ReportPos
			out = append(out, r)
		}
	}
	return out
}
