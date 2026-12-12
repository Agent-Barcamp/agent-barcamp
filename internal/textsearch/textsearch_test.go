package textsearch

import (
	"strings"
	"testing"
)

func TestTerms(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain words only, 42 times", ""},
		{"see internal/store/searchIndex.go", "internal store searchindex.go searchindex search index go"},
		{"PROJ-1234 and PROJ-1234 again", "proj1234 proj 1234"},
		{"fix_agent_barcamp", "fixagentbarcamp fix agent barcamp"},
		{"sha256sum", "sha256sum sha 256 sum"},
		// SHAs and other hex strings stay whole: the parser keeps them
		{"reverted 9f3c2a7e41b0", ""},
		{"/src/internal/webhooks/handler.go:142", "src internal webhooks handler.go handler go 142"},
		{"HTTPServer", "httpserver http server"},
		{"v2.", ""},
		// runs without two letters in a row, such as times and UUIDs, are left out
		{"at 2026-11-02T08:12:44Z lock 7d1c0b52-6c2e-41f8", ""},
		{`{"file_path":"src/a_b.ts"}`, "filepath file path src a_b.ts ts"},
	} {
		if got := Terms(c.in); got != c.want {
			t.Errorf("Terms(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		in       string
		all, any string
	}{
		{"billing", `'billing'`, `'billing'`},
		{"billing migration", `'billing' & 'migration'`, `'billing' | 'migration'`},
		{"uploadRetry", `('uploadRetry' | 'uploadretry' | 'upload' <-> 'retry')`, `('uploadRetry' | 'uploadretry' | 'upload' <-> 'retry')`},
		{"PROJ-123", `('PROJ-123' | 'proj123' | 'proj' <-> '123')`, `('PROJ-123' | 'proj123' | 'proj' <-> '123')`},
		{"internal/store/x.go", `('internal/store/x.go' | 'internal' & 'store' & 'x.go')`, `('internal/store/x.go' | 'internal' & 'store' & 'x.go')`},
		{"a -b", `'a' & !'b'`, `'a' & !'b'`},
		{"a c -b", `'a' & 'c' & !'b'`, `('a' | 'c') & !'b'`},
		{"9f3c2a7", `'9f3c2a7':*`, `'9f3c2a7':*`},
		{`"lock timeout" -kafka`, `'lock timeout' & !'kafka'`, `'lock timeout' & !'kafka'`},
		// relaxed, at least two of three or more clauses must match
		{`a b or c d`, `'a' & ('b' | 'c') & 'd'`, `'a' & ('b' | 'c') | 'a' & 'd' | ('b' | 'c') & 'd'`},
		{`a b c -x`, `'a' & 'b' & 'c' & !'x'`, `('a' & 'b' | 'a' & 'c' | 'b' & 'c') & !'x'`},
		{`it's -"no way"`, `'it''s' & !'no way'`, `'it''s' & !'no way'`},
		{`back\slash`, `'back\\slash'`, `'back\\slash'`},
		{`"unterminated phrase`, `'unterminated phrase'`, `'unterminated phrase'`},
		{"or alone or", `'alone'`, `'alone'`},
	} {
		q := Parse(c.in)
		if got := q.TSQuery(false); got != c.all {
			t.Errorf("Parse(%q).TSQuery(false) = %s, want %s", c.in, got, c.all)
		}
		if got := q.TSQuery(true); got != c.any {
			t.Errorf("Parse(%q).TSQuery(true) = %s, want %s", c.in, got, c.any)
		}
	}
}

func TestParseCounts(t *testing.T) {
	if q := Parse("-only -excluded"); q.Positive() != 0 {
		t.Fatalf("positive %d", q.Positive())
	}
	if q := Parse(`a "b c" or d -e`); q.Positive() != 3 || !q.Relaxable() {
		t.Fatalf("positive %d", q.Positive())
	}
	if q := Parse(`a or b`); q.Relaxable() {
		t.Fatal("a query of one clause has nothing to relax")
	}
}

func TestFragments(t *testing.T) {
	got := Parse(`searchInd "a phrase" -excluded ab PROJ-12 or x`).Fragments()
	if strings.Join(got, ",") != "searchind,proj-12" {
		t.Fatalf("fragments %q", got)
	}
}

func TestPhrase(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`retry budget`, `'retry' <-> 'budget'`},
		{`"state lock" -kafka`, `'state lock'`},
		{`FetchUserProfile deprecated alias`, `'FetchUserProfile' <-> 'deprecated' <-> 'alias'`},
		{`retry`, ``},
		{`"lock"`, ``},
		{`reindex alias or "alias swap"`, ``},
	} {
		if got := Parse(c.in).Phrase(); got != c.want {
			t.Errorf("Parse(%q).Phrase() = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFragmentClauses(t *testing.T) {
	got := Parse(`searchInd "a phrase" -excluded ab PROJ-12 or x`).FragmentClauses()
	if len(got) != 4 || !got[0] || got[1] || got[2] || !got[3] {
		t.Fatalf("fragment clauses %v", got)
	}
}

func TestHighlight(t *testing.T) {
	q := Parse("searchIndex PROJ-123")
	text := "Read internal/store/searchIndex.go for PROJ-123 now"
	if got := q.Highlight(text, 300); got != "Read internal/store/**searchIndex**.go for **PROJ-123** now" {
		t.Fatalf("highlight %q", got)
	}
	// short needles match whole words only
	if got := Parse("go").Highlight("going to go", 300); got != "going to **go**" {
		t.Fatalf("short %q", got)
	}
	// a long text gets a window around the first match, with ellipses
	long := strings.Repeat("filler words here ", 40) + "the needle sits here " + strings.Repeat("more filler ", 40)
	got := Parse("needle").Highlight(long, 120)
	if !strings.Contains(got, "**needle**") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") || len([]rune(got)) > 126 {
		t.Fatalf("window %q", got)
	}
	// no match: the start of the text
	if got := Parse("absent").Highlight("short text", 300); got != "short text" {
		t.Fatalf("no match %q", got)
	}
	// Markdown emphasis in the text never runs into the markers, so that
	// splitting at ** finds exactly the matches.
	for text, want := range map[string]string{
		"Add a **retry budget**: at most 10%": "Add a **retry** **budget**: at most 10%",
		"an *retry* and 2 ** 3":               "an **retry** and 2  3",
		"**retry*budget**":                    "**retry****budget**",
	} {
		if got := Parse("retry budget").Highlight(text, 300); got != want {
			t.Errorf("emphasis: %q gives %q, want %q", text, got, want)
		}
	}
	// non-ASCII text keeps its offsets
	if got := Parse("straße").Highlight("Die STRASSE und die Straße", 300); got != "Die STRASSE und die **Straße**" {
		t.Fatalf("unicode %q", got)
	}
}
