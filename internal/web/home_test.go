package web_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// stop ends a session.
func (a *app) stop(devToken, sessionID string) {
	a.t.Helper()
	state := api.StateEnded
	if s := a.apiAs(devToken, "PATCH", "/api/v1/sessions/"+sessionID, api.UpdateSessionRequest{State: &state}, nil); s != http.StatusOK {
		a.t.Fatalf("stop: %d", s)
	}
}

var listItem = regexp.MustCompile(`(?s)<li[ >].*?</li>`)

// row returns the entry of Just happened that holds text.
func row(t *testing.T, happened, text string) string {
	t.Helper()
	for _, li := range listItem.FindAllString(happened, -1) {
		if strings.Contains(li, text) {
			return li
		}
	}
	t.Fatalf("no row with %q in %s", text, happened)
	return ""
}

// Just happened has one line per message, newest first: time, room, which
// way it went for the viewer, kind, sender and subject, linked to the
// message in its thread.
func TestJustHappenedRows(t *testing.T) {
	a := newApp(t, options{})
	mine, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	other, _ := a.register(aliceDev, "a2", "acme/api", "Client")
	peer, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	long := strings.Repeat("long ", 30)
	warning := a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, RoomID: room.ID, Kind: api.KindWarning,
		Subject: "main is frozen", Body: "hidden detail"})
	answer := a.postAs(aliceDev, api.PostMessageRequest{SessionID: mine.ID, RoomID: room.ID, ThreadID: warning.ID, Kind: api.KindAnswer,
		Subject: "nothing unpushed", Body: "hidden detail"})
	a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, RoomID: room.ID, Kind: api.KindNote,
		Body: "\n  \n**docs** build " + long + "\nhidden detail"})
	a.postAs(aliceDev, api.PostMessageRequest{SessionID: mine.ID, ToSessionID: other.ID, Kind: api.KindQuestion,
		Subject: "between my own", Body: "hidden detail"})

	_, body, _ := a.login("alice", "acme-devs").get("/")
	happened := section(t, body, "happened-h")
	if strings.Contains(happened, "hidden detail") {
		t.Errorf("the list shows the text: %s", happened)
	}
	at := -1
	for _, subject := range []string{"between my own", "docs build", "nothing unpushed", "main is frozen"} {
		i := strings.Index(happened, subject)
		if i < at {
			t.Errorf("%q is not newest first: %s", subject, happened)
		}
		at = i
	}
	for text, want := range map[string][]string{
		"main is frozen": {"#acme/api", "▼", ">received<", ">!<", ">warning<", ">" + peer.SessionHandle + "<",
			`href="/rooms/` + room.ID + `?thread=` + warning.ID + `#t-` + warning.ID + `"`, "data-local=\"stamp\""},
		"nothing unpushed": {"▲", ">sent<", ">=<", ">answer<", ">" + mine.SessionHandle + "<",
			`href="/rooms/` + room.ID + `?thread=` + warning.ID + `#t-` + answer.ID + `"`},
		"between my own": {">direct<", "▲", ">sent<", ">?<", ">question<"},
		"docs build":     {"▼", ">·<", ">note<", "…</a>"},
	} {
		li := row(t, happened, text)
		for _, w := range want {
			if !strings.Contains(li, w) {
				t.Errorf("row %q lacks %q: %s", text, w, li)
			}
		}
	}
	if li := row(t, happened, "docs build"); strings.Contains(li, strings.TrimSpace(long)) {
		t.Errorf("the line without a subject is not cut: %s", li)
	}
}

// Stopped sessions are a count beside the fire, of those the viewer may
// read, and take no place in the list.
func TestStoppedSessionsAreCounted(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	for i := range 16 {
		a.postAs(aliceDev, api.PostMessageRequest{SessionID: sess.ID, RoomID: room.ID, Kind: api.KindNote, Body: fmt.Sprintf("step %02d", i)})
	}
	for i := range 3 {
		s, _ := a.register(bobDev, fmt.Sprintf("old%d", i), "acme/api", "done")
		a.stop(bobDev, s.ID)
	}

	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/")
	happened := section(t, body, "happened-h")
	if n := len(listItem.FindAllString(happened, -1)); n != 15 {
		t.Errorf("%d entries, want 15 messages: %s", n, happened)
	}
	if strings.Contains(happened, "stopped") || strings.Contains(happened, "step 00") {
		t.Errorf("Just happened: %s", happened)
	}
	if fire := section(t, body, "fire-h"); !strings.Contains(fire, "3 stopped sessions in total") {
		t.Errorf("no count of stopped sessions: %s", fire)
	}
	// The count is not of one room, so a room's fire goes without.
	if _, body, _ := alice.get("/?room=" + room.ID); strings.Contains(body, "stopped session") {
		t.Errorf("the fire of one room counts all stopped sessions: %s", section(t, body, "fire-h"))
	}
	if _, body, _ := a.login("frank", "newbies").get("/"); strings.Contains(body, "stopped session") {
		t.Errorf("sessions frank may not read are counted: %s", section(t, body, "fire-h"))
	}
}
