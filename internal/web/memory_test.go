package web_test

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func (a *app) uploadTurn(devToken, sessionID string, seq int, content string) {
	a.t.Helper()
	req := api.UploadTurnRequest{Entries: []api.TranscriptEntry{{
		Key: "k" + strconv.Itoa(seq), At: time.Now(), Role: "user", Content: content,
	}}}
	if s := a.apiAs(devToken, "PUT", "/api/v1/sessions/"+sessionID+"/turns/"+strconv.Itoa(seq), req, nil); s != http.StatusNoContent {
		a.t.Fatalf("upload turn %d: %d", seq, s)
	}
}

func TestMemoryViews(t *testing.T) {
	a := newApp(t, options{})
	sess, _ := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	a.uploadTurn("dev:alice:acme-devs", sess.ID, 1, "deploy the <b>widget</b> pipeline")
	a.uploadTurn("dev:alice:acme-devs", sess.ID, 2, "rollback plan for the gadget")
	alice := a.login("alice", "acme-devs")
	bob := a.login("bob", "acme-devs")
	carol := a.login("carol")
	page := "/sessions/" + sess.ID

	// Turns render as escaped text, with the retention once; only the
	// owner manages them.
	_, body, _ := alice.get(page)
	for _, want := range []string{page + "?turn=1#turn-1", "deploy the &lt;b&gt;widget&lt;/b&gt; pipeline", "kept for 90 days", "Pin past retention", "Delete transcript"} {
		if !strings.Contains(body, want) {
			t.Errorf("owner's session page lacks %q", want)
		}
	}
	_, body, _ = bob.get(page)
	if !strings.Contains(body, "rollback plan") || strings.Contains(body, "Delete transcript") {
		t.Fatalf("reader's session page: %s", body)
	}
	if s, _, _ := carol.get(page); s != http.StatusNotFound {
		t.Fatalf("carol reads the session: %d", s)
	}
	if s, _, _ := bob.post(page+"/turns/1/delete", url.Values{"csrf": {bob.csrf()}}); s != http.StatusNotFound {
		t.Fatalf("bob deletes alice's turn: %d", s)
	}

	// Search finds turns, highlights matches and marks peer content.
	_, body, _ = bob.get("/search?q=widget")
	for _, want := range []string{"<mark>widget</mark>", "peer content", page + "?turn=1&amp;q=widget#turn-1"} {
		if !strings.Contains(body, want) {
			t.Errorf("search lacks %q: %s", want, body)
		}
	}
	if _, body, _ := carol.get("/search?q=widget"); strings.Contains(body, "widget</mark>") {
		t.Fatal("carol finds alice's turn")
	}

	// Alice sees that bob read her transcript.
	_, body, _ = alice.get("/me")
	if !strings.Contains(body, "Bob") || !strings.Contains(body, "turns") {
		t.Fatalf("access log: %s", body)
	}

	// A quarantined turn is hidden from readers; its owner releases it.
	ctx := context.Background()
	for {
		turn, ok, err := a.st.ClaimScan(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		var rules []string
		if turn.TurnSeq == 2 {
			rules = []string{"FakeKey"}
		}
		if _, err := a.st.FinishScan(ctx, turn, rules); err != nil {
			t.Fatal(err)
		}
	}
	if _, body, _ := bob.get(page); strings.Contains(body, "rollback plan") {
		t.Fatal("reader sees a quarantined turn")
	}
	_, body, _ = alice.get(page)
	if !strings.Contains(body, "Held for review") || !strings.Contains(body, "FakeKey") || !strings.Contains(body, "/turns/2/release") {
		t.Fatalf("owner's quarantine view: %s", body)
	}
	token := alice.csrf()
	if s, loc, _ := alice.post(page+"/turns/2/release", url.Values{"csrf": {token}}); s != http.StatusSeeOther || loc != page+"?turn=2&done=released#turn-2" {
		t.Fatalf("release: %d %s", s, loc)
	}
	if _, body, _ := bob.get(page); !strings.Contains(body, "rollback plan") {
		t.Fatal("released turn still hidden")
	}

	// Pin and unpin.
	if s, _, _ := alice.post(page+"/pin", url.Values{"csrf": {token}, "reason": {"incident review"}}); s != http.StatusSeeOther {
		t.Fatalf("pin: %d", s)
	}
	if _, body, _ := alice.get(page); !strings.Contains(body, "incident review") || !strings.Contains(body, "Unpin") {
		t.Fatalf("pinned page: %s", body)
	}
	if s, _, _ := alice.post(page+"/pin", url.Values{"csrf": {token}}); s != http.StatusBadRequest {
		t.Fatalf("pin without reason: %d", s)
	}
	if s, _, _ := alice.post(page+"/unpin", url.Values{"csrf": {token}}); s != http.StatusSeeOther {
		t.Fatalf("unpin: %d", s)
	}

	// Delete one turn, then purge the session.
	if s, _, _ := alice.post(page+"/turns/1/delete", url.Values{"csrf": {token}}); s != http.StatusSeeOther {
		t.Fatalf("delete turn: %d", s)
	}
	if _, body, _ := alice.get(page); strings.Contains(body, "widget") {
		t.Fatal("deleted turn still shown")
	}
	s, loc, _ := alice.post(page+"/purge", url.Values{"csrf": {token}})
	if s != http.StatusSeeOther || loc != "/me?messages=0&summaries=0&turns=1" {
		t.Fatalf("purge session: %d %s", s, loc)
	}
}

func TestAdminPurge(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	a.uploadTurn("dev:alice:acme-devs", sess.ID, 1, "something")
	alice := a.login("alice", "acme-devs")
	alice.post("/rooms/"+room.ID+"/messages", url.Values{"kind": {"note"}, "body": {"hi"}, "csrf": {alice.csrf()}})

	if s, _, _ := alice.post("/admin/purge", url.Values{"csrf": {alice.csrf()}, "person": {"alice"}}); s != http.StatusForbidden {
		t.Fatalf("non-admin purge: %d", s)
	}
	root := a.login("root", "admins")
	token := root.csrf()
	if s, _, _ := root.post("/admin/purge", url.Values{"csrf": {token}, "person": {"alice"}, "session_id": {sess.ID}}); s != http.StatusBadRequest {
		t.Fatalf("session and person: %d", s)
	}
	s, loc, _ := root.post("/admin/purge", url.Values{"csrf": {token}, "person": {"alice"}})
	if s != http.StatusSeeOther || loc != "/admin?messages=1&summaries=0&turns=1" {
		t.Fatalf("admin purge: %d %s", s, loc)
	}
	if _, body, _ := root.get(loc); !strings.Contains(body, "Deleted 1 message, 1 transcript part and no summaries") {
		t.Fatalf("admin page after purge: %s", body)
	}
}
