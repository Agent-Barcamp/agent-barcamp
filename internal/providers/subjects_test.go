package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitLabSubjects(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/acme%2Fapi":
			_, _ = w.Write([]byte(`{"id": 7}`))
		case "/api/v4/projects/7/merge_requests/1":
			_, _ = w.Write([]byte(`{"state": "opened"}`))
		case "/api/v4/projects/7/merge_requests/2":
			_, _ = w.Write([]byte(`{"state": "merged"}`))
		case "/api/v4/projects/7/repository/branches/feat%2Fx":
			_, _ = w.Write([]byte(`{"name": "feat/x"}`))
		case "/api/v4/projects/7/merge_requests/500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	g, err := NewGitLab(GitLabConfig{BaseURL: ts.URL, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	mrs, branches := g.MergeRequests(), g.Branches()
	for _, c := range []struct {
		p         SubjectProvider
		repo, key string
		want      SubjectState
		fails     bool
	}{
		{mrs, "acme/api", "1", SubjectState{Exists: true}, false},
		{mrs, "acme/api", "2", SubjectState{Exists: true, Ended: true}, false},
		{mrs, "acme/api", "3", SubjectState{}, false},
		{mrs, "acme/api", "500", SubjectState{}, true},
		{branches, "acme/api", "feat/x", SubjectState{Exists: true}, false},
		{branches, "acme/api", "gone", SubjectState{Ended: true}, false},
		// an unknown project says nothing about its branches
		{branches, "acme/hidden", "gone", SubjectState{}, false},
	} {
		got, err := c.p.Subject(context.Background(), c.repo, c.key)
		if got != c.want || (err != nil) != c.fails {
			t.Errorf("%s %s: %+v, %v; want %+v, fails %v", c.repo, c.key, got, err, c.want, c.fails)
		}
	}
}
