// Package searcheval holds the search evaluation: a synthetic corpus of
// agent sessions, a labelled query set and the ranking metrics. The runner
// lives in the server's tests (TestSearchEvaluation), which loads the
// corpus through the API and searches it as an agent would.
package searcheval

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// K is the cut-off of every metric.
const K = 10

// Scores are the metrics of one ranking, or the mean of several.
type Scores struct {
	Recall float64
	NDCG   float64
	MRR    float64
}

// Score rates a ranking of document labels against the relevant ones:
// recall@K, nDCG@K with binary relevance and the reciprocal rank of the
// first relevant document within K. Repeated labels count once, at their
// first position, so that several hits of one document do not inflate the
// numbers.
func Score(ranking []string, relevant []string) Scores {
	rel := map[string]bool{}
	for _, r := range relevant {
		rel[r] = true
	}
	var (
		s     Scores
		found int
		dcg   float64
		seen  = map[string]bool{}
		pos   int
	)
	for _, doc := range ranking {
		if seen[doc] {
			continue
		}
		seen[doc] = true
		pos++
		if pos > K {
			break
		}
		if !rel[doc] {
			continue
		}
		found++
		dcg += 1 / math.Log2(float64(pos)+1)
		if s.MRR == 0 {
			s.MRR = 1 / float64(pos)
		}
	}
	if len(rel) == 0 {
		return s
	}
	var ideal float64
	for i := 1; i <= min(len(rel), K); i++ {
		ideal += 1 / math.Log2(float64(i)+1)
	}
	s.Recall = float64(found) / float64(len(rel))
	s.NDCG = dcg / ideal
	return s
}

// Report collects the scores of queries by category.
type Report struct {
	byCategory map[string][]Scores
}

// Add records the scores of one query.
func (r *Report) Add(category string, s Scores) {
	if r.byCategory == nil {
		r.byCategory = map[string][]Scores{}
	}
	r.byCategory[category] = append(r.byCategory[category], s)
}

func mean(list []Scores) Scores {
	var m Scores
	for _, s := range list {
		m.Recall += s.Recall
		m.NDCG += s.NDCG
		m.MRR += s.MRR
	}
	n := float64(max(len(list), 1))
	return Scores{Recall: m.Recall / n, NDCG: m.NDCG / n, MRR: m.MRR / n}
}

// Mean returns the mean scores of a category, or of all queries for "".
func (r *Report) Mean(category string) Scores {
	if category != "" {
		return mean(r.byCategory[category])
	}
	var all []Scores
	for _, list := range r.byCategory {
		all = append(all, list...)
	}
	return mean(all)
}

// Table renders the means per category and overall as a Markdown table.
func (r *Report) Table() string {
	cats := make([]string, 0, len(r.byCategory))
	for c := range r.byCategory {
		cats = append(cats, c)
	}
	slices.Sort(cats)
	var b strings.Builder
	b.WriteString("| Category | Queries | Recall@10 | nDCG@10 | MRR |\n|---|---|---|---|---|\n")
	row := func(name string, n int, s Scores) {
		fmt.Fprintf(&b, "| %s | %d | %.3f | %.3f | %.3f |\n", name, n, s.Recall, s.NDCG, s.MRR)
	}
	total := 0
	for _, c := range cats {
		row(c, len(r.byCategory[c]), r.Mean(c))
		total += len(r.byCategory[c])
	}
	row("all", total, r.Mean(""))
	return b.String()
}
