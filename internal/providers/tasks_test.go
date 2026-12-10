package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPattern(t *testing.T) {
	p, err := NewPattern(DefaultKeyPattern)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if task, _ := p.Lookup(ctx, "PROJ-12"); !task.Exists || task.Done {
		t.Errorf("Lookup(PROJ-12) = %+v", task)
	}
	if task, _ := p.Lookup(ctx, "xPROJ-12"); task.Exists {
		t.Errorf("Lookup(xPROJ-12) = %+v", task)
	}
	if got := TicketFromBranch(p, "feat/PROJ-319-thing"); got != "PROJ-319" {
		t.Errorf("TicketFromBranch = %q", got)
	}
	if got := TicketFromBranch(p, "main"); got != "" {
		t.Errorf("TicketFromBranch(main) = %q", got)
	}
	if _, err := NewPattern("("); err == nil {
		t.Error("want error for invalid pattern")
	}
}

func fakeJira(t *testing.T, wantAuth string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("fields") != "status" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/rest/api/2/issue/PROJ-1":
			_, _ = w.Write([]byte(`{"key":"PROJ-1","fields":{"status":{"statusCategory":{"key":"indeterminate"}}}}`))
		case "/rest/api/2/issue/PROJ-2":
			_, _ = w.Write([]byte(`{"key":"PROJ-2","fields":{"status":{"statusCategory":{"key":"done"}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestJira(t *testing.T) {
	cases := []struct {
		name, user, auth string
	}{
		{"bearer", "", "Bearer tok"},
		{"basic", "bot@example.org", "Basic Ym90QGV4YW1wbGUub3JnOnRvaw=="},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeJira(t, c.auth)
			defer srv.Close()
			j, err := NewJira(JiraConfig{BaseURL: srv.URL, User: c.user, Token: "tok"})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			want := map[string]Task{
				"PROJ-1":    {Exists: true},
				"PROJ-2":    {Exists: true, Done: true},
				"PROJ-3":    {},
				"not-a-key": {},
			}
			for key, w := range want {
				got, err := j.Lookup(ctx, key)
				if err != nil || got != w {
					t.Errorf("Lookup(%s) = %+v, %v; want %+v", key, got, err, w)
				}
			}
		})
	}
}

func TestJiraErrorPropagates(t *testing.T) {
	srv := fakeJira(t, "Bearer right")
	defer srv.Close()
	j, _ := NewJira(JiraConfig{BaseURL: srv.URL, Token: "wrong"})
	if _, err := j.Lookup(context.Background(), "PROJ-1"); err == nil {
		t.Fatal("want error for refused token")
	}
}
