package agent

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// helperFor is a helper enrolled as person at the real server.
func helperFor(t *testing.T, server, person string) *testHelper {
	t.Helper()
	dir, err := os.MkdirTemp("", "bcr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: server, Name: person, DevPerson: person + ":acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	return startHelperAt(t, nil, paths, nil)
}

// A claimed directory is told to another person's session that edits below
// it, a scoped question reaches the claimant outside the room, and a pinned
// note is told on touch until it is deleted.
func TestResponsibilitiesEndToEnd(t *testing.T) {
	ts := realServer(t)
	ctx := context.Background()
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "feat/login")
	register := func(h *testHelper, id string, req api.HelperRegisterRequest) api.RegisterSessionResponse {
		req.Harness, req.HarnessSessionID, req.Cwd, req.PID = api.HarnessClaudeCode, id, repo, os.Getpid()
		var reg api.RegisterSessionResponse
		if err := h.local.Do(ctx, "POST", "/v1/sessions", req, &reg); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the helper's event stream", func() bool { return h.agent.Status(id).Connected })
		return reg
	}

	alice := helperFor(t, ts.URL, "alice")
	transcript := filepath.Join(alice.dir, "s.jsonl")
	inbox := newFakeInbox(t, alice.dir, transcript)
	claimant := register(alice, "a-1", api.HelperRegisterRequest{TranscriptPath: transcript, InboxSocket: inbox.path})
	dirScope := api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: "ci/pipeline"}
	mine := "/v1/sessions/" + claimant.Session.ID + "/responsibilities"
	if err := alice.local.Do(ctx, "POST", mine, api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{dirScope}, Term: api.Term{WhileSession: true}}, nil); err != nil {
		t.Fatal(err)
	}
	room := alice.joinRoom(t, claimant.Session.ID, api.RoomRepo, "acme/api")
	if err := alice.local.Do(ctx, "POST", "/v1/rooms/"+room+"/leave", api.LeaveRoomRequest{SessionID: claimant.Session.ID}, nil); err != nil {
		t.Fatal(err)
	}

	bob := helperFor(t, ts.URL, "bob")
	editor := register(bob, "b-1", api.HelperRegisterRequest{})
	touch := func(path string) string {
		t.Helper()
		var out api.HelperTouchResponse
		if err := bob.local.Do(ctx, "POST", "/v1/sessions/b-1/touch", api.HelperTouchRequest{Cwd: repo, Paths: []string{path}}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Text
	}
	if text := touch("ci/pipeline/a.yml"); !strings.Contains(text, claimant.Session.SessionHandle+" claims ci/pipeline/") {
		t.Fatalf("first edit: %q", text)
	}
	if text := touch("ci/pipeline/b.yml"); text != "" {
		t.Fatalf("told twice: %q", text)
	}

	var posted api.PostMessageResponse
	if err := bob.local.Do(ctx, "POST", "/v1/messages", api.PostMessageRequest{SessionID: editor.Session.ID, RoomID: room, Kind: api.KindQuestion,
		Body: "may I change the runners?", Scope: &dirScope}, &posted); err != nil {
		t.Fatal(err)
	}
	if r := posted.Reach; r == nil || len(r.Sessions) != 1 || r.Sessions[0].SessionID != claimant.Session.ID {
		t.Fatalf("reach %+v", posted.Reach)
	}
	eventually(t, "the question in the claimant's inbox", func() bool { return inbox.count(MessageMarker(posted.ID)) == 1 })
	if c := inbox.contents()[0]; !strings.Contains(c, "about path:acme/api:ci/pipeline") || strings.Contains(c, "runners") {
		t.Fatalf("notice %q", c)
	}
	var read api.MessageLookup
	eventually(t, "the delivery's reason", func() bool {
		err := alice.local.Do(ctx, "GET", "/v1/messages/"+posted.ID+"?harness_session_id="+url.QueryEscape("a-1"), nil, &read)
		return err == nil && read.Delivery != nil && read.Delivery.Reason == api.ReasonClaim
	})

	carol := client.New(ts.URL, "dev:carol:acme-devs")
	creg, err := carol.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", Repo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	pin := func(key, body string) string {
		m, err := carol.PostMessage(ctx, api.PostMessageRequest{SessionID: creg.Session.ID, RoomID: room, Kind: api.KindNote, Body: body,
			Scope: &api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: key}}, "")
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	kept := pin("docs", "regenerate the index")
	if text := touch("docs/a.md"); !strings.Contains(text, MessageMarker(kept)) || strings.Contains(text, "regenerate") {
		t.Fatalf("pinned: %q", text)
	}
	gone := pin("deploy", "frozen")
	if err := carol.DeleteMessage(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if text := touch("deploy/values.yaml"); text != "" {
		t.Fatalf("after deletion: %q", text)
	}

	// an alert is not touched by an edit: its note comes when it is taken on
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	m, err := carol.PostMessage(ctx, api.PostMessageRequest{SessionID: creg.Session.ID, RoomID: room, Kind: api.KindNote, Body: "clear tmp",
		Scope: &alert}, "")
	if err != nil {
		t.Fatal(err)
	}
	var out api.HelperTouchResponse
	if err := bob.local.Do(ctx, "POST", "/v1/sessions/b-1/touch", api.HelperTouchRequest{Scopes: []api.Scope{alert}}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Text, MessageMarker(m.ID)) {
		t.Fatalf("taken on: %q", out.Text)
	}
	var held []api.Responsibility
	if err := bob.local.Do(ctx, "GET", "/v1/sessions/"+editor.Session.ID+"/responsibilities", nil, &held); err != nil {
		t.Fatal(err)
	}
	for _, r := range held {
		if r.Scope == alert {
			t.Fatalf("asking recorded it: %+v", r)
		}
	}
}
