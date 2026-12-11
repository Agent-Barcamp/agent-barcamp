package web_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Mine has a Privacy section with two lasting switches: memory off for
// every session, and Agent Barcamp's chat off.
func TestPrivacySwitches(t *testing.T) {
	prefs := map[string]string{"memory": "on", "chat": "on"}
	var put []map[string]string
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/me/preferences" {
				next.ServeHTTP(w, r)
				return
			}
			if r.Method == "PUT" {
				var p map[string]string
				_ = json.NewDecoder(r.Body).Decode(&p)
				put = append(put, p)
				prefs = p
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(prefs)
		})
	}})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/me")
	privacy := section(t, body, "privacy-h")
	for _, want := range []string{`action="/me/preferences"`, `name="memory" value="off"`, `name="chat" value="off"`, `role="switch"`,
		"Memory off for all my sessions", "Chat off"} {
		if !strings.Contains(privacy, want) {
			t.Errorf("privacy lacks %q: %s", want, privacy)
		}
	}
	if strings.Contains(privacy, "checked") {
		t.Error("a switch is on although both preferences are on")
	}
	s, loc, _ := alice.post("/me/preferences", url.Values{"csrf": {alice.csrf()}, "memory": {"off"}})
	if s != http.StatusSeeOther || loc != "/me?saved=privacy#privacy-h" || len(put) != 1 || put[0]["memory"] != "off" || put[0]["chat"] != "on" {
		t.Fatalf("save: %d %s %v", s, loc, put)
	}
	_, body, _ = alice.get(loc)
	privacy = section(t, body, "privacy-h")
	if !strings.Contains(privacy, `name="memory" value="off" checked`) || strings.Contains(privacy, `name="chat" value="off" checked`) ||
		!strings.Contains(privacy, "Saved.") {
		t.Errorf("after saving: %s", privacy)
	}
	// A server without preferences says so instead of offering switches
	// that would fail.
	b := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/me/preferences" {
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}})
	if _, body, _ := b.login("alice", "acme-devs").get("/me"); !strings.Contains(section(t, body, "privacy-h"), "does not offer these switches yet") {
		t.Errorf("privacy without the API: %s", section(t, body, "privacy-h"))
	}
}
