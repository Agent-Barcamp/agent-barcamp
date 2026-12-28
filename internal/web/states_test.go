package web_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A silent session is away on every page, and one that ended reads as
// stopped.
func TestSessionStatePages(t *testing.T) {
	a := newApp(t, options{})
	quiet, room := a.repoRoom("dev:alice:acme-devs", "quiet", "acme/api")
	stopped, _ := a.repoRoom("dev:alice:acme-devs", "stopped", "acme/api")
	if s := a.apiAs("dev:alice:acme-devs", "POST", "/api/v1/sessions/"+stopped.ID+"/end", nil, nil); s != http.StatusOK {
		t.Fatalf("end: %d", s)
	}
	if _, err := a.pool.Exec(context.Background(),
		`UPDATE sessions SET last_seen_at = now() - interval '4 minutes' WHERE id = $1`, quiet.ID); err != nil {
		t.Fatal(err)
	}
	b := a.login("alice", "acme-devs")
	page := func(path string) string {
		t.Helper()
		status, body, _ := b.get(path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: %d", path, status)
		}
		return body
	}
	for _, path := range []string{"/sessions", "/me"} {
		body := page(path)
		for _, want := range []string{`dot-away`, `away since <time`, `>stopped<`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
		if strings.Contains(body, ">idle") || strings.Contains(body, ">ended") {
			t.Errorf("%s shows a stale or old state", path)
		}
	}
	if body := page("/sessions/" + quiet.ID); !strings.Contains(body, "away since <time") {
		t.Error("the session page does not say away")
	}
	if body := page("/sessions/" + stopped.ID); !strings.Contains(body, "· stopped <time") || strings.Contains(body, " ended") {
		t.Error("the session page does not say stopped")
	}
	if body := page("/?scope=all"); !strings.Contains(body, "of alice") || !strings.Contains(body, " stopped</span>") {
		t.Error("the feed does not say stopped")
	}
	// only sessions heard from lately sit around the fire
	for _, path := range []string{"/", "/rooms/" + room.ID} {
		if body := page(path); strings.Contains(body, `href="/sessions/`+quiet.ID+`">`) && strings.Contains(body, `class="seat"`) {
			t.Errorf("%s seats a silent session", path)
		}
	}
	var got api.Session
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/sessions/"+quiet.ID, nil, &got)
	if got.State != api.StateAway {
		t.Errorf("api state %q", got.State)
	}
}
