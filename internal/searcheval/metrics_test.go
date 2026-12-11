package searcheval

import (
	"math"
	"strings"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestScore(t *testing.T) {
	for _, c := range []struct {
		name     string
		ranking  []string
		relevant []string
		want     Scores
	}{
		{"first hit", []string{"a", "x", "y"}, []string{"a"}, Scores{1, 1, 1}},
		{"second hit", []string{"x", "a"}, []string{"a"}, Scores{1, 1 / math.Log2(3), 0.5}},
		{"miss", []string{"x", "y"}, []string{"a"}, Scores{}},
		{"half found", []string{"a", "x"}, []string{"a", "b"}, Scores{0.5, 1 / (1 + 1/math.Log2(3)), 1}},
		// a repeated label counts once, so b moves up to position 2
		{"duplicates", []string{"x", "x", "b"}, []string{"b"}, Scores{1, 1 / math.Log2(3), 0.5}},
		{"beyond K", append(strings.Split("1 2 3 4 5 6 7 8 9 10", " "), "a"), []string{"a"}, Scores{}},
	} {
		got := Score(c.ranking, c.relevant)
		if !near(got.Recall, c.want.Recall) || !near(got.NDCG, c.want.NDCG) || !near(got.MRR, c.want.MRR) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestReport(t *testing.T) {
	var r Report
	r.Add("b", Scores{1, 1, 1})
	r.Add("a", Scores{0, 0, 0})
	r.Add("a", Scores{1, 0.5, 0.5})
	if m := r.Mean("a"); !near(m.Recall, 0.5) || !near(m.NDCG, 0.25) {
		t.Fatalf("mean a %+v", m)
	}
	if m := r.Mean(""); !near(m.Recall, 2.0/3) {
		t.Fatalf("mean all %+v", m)
	}
	want := "| a | 2 | 0.500 | 0.250 | 0.250 |\n| b | 1 | 1.000 | 1.000 | 1.000 |\n| all | 3 | 0.667 | 0.500 | 0.500 |\n"
	if got := r.Table(); !strings.HasSuffix(got, want) {
		t.Fatalf("table:\n%s", got)
	}
}

// TestQueriesNameCorpusDocuments checks that every relevant label of the
// query set exists in the corpus, and that the set is large enough.
func TestQueriesNameCorpusDocuments(t *testing.T) {
	docs := map[string]bool{}
	for _, s := range Corpus() {
		for _, turn := range s.Turns {
			docs[TurnLabel(s.Label, turn.Seq)] = true
		}
		if s.Summary != "" {
			docs[SummaryLabel(s.Label)] = true
		}
		for _, m := range s.Messages {
			docs[MessageLabel(m.Label)] = true
		}
	}
	qs := Queries()
	if len(qs) < 30 {
		t.Fatalf("%d queries, want at least 30", len(qs))
	}
	cats := map[string]int{}
	for _, q := range qs {
		cats[q.Category]++
		if len(q.Relevant) == 0 {
			t.Errorf("query %q has no relevant documents", q.Q)
		}
		for _, r := range q.Relevant {
			if !docs[r] {
				t.Errorf("query %q names %s, which the corpus lacks", q.Q, r)
			}
		}
	}
	for _, c := range []string{CatIdentifier, CatNatural, CatMultiWord, CatSyntax} {
		if cats[c] < 4 {
			t.Errorf("category %s has %d queries", c, cats[c])
		}
	}
}

func TestCorpusIsDeterministic(t *testing.T) {
	a, b := Corpus(), Corpus()
	if len(a) != len(b) || len(a) < 100 {
		t.Fatalf("corpus sizes %d %d", len(a), len(b))
	}
	for i := range a {
		if len(a[i].Turns) != len(b[i].Turns) || a[i].Turns[0].Entries[0].Content != b[i].Turns[0].Entries[0].Content {
			t.Fatalf("session %d differs", i)
		}
	}
}
