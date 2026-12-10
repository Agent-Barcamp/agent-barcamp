package agent

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func TestMemoryEndpointsAndSearch(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "m1"})
	ctx := context.Background()
	var turns []api.HelperTurn
	if err := h.local.Do(ctx, "GET", "/v1/turns/m1", nil, &turns); err != nil || turns == nil || len(turns) != 0 {
		t.Fatalf("turns = %v, %v", turns, err)
	}
	var le *LocalError
	if err := h.local.Do(ctx, "GET", "/v1/turns/unknown", nil, &turns); !errors.As(err, &le) || le.Status != 404 {
		t.Fatalf("turns of unknown session = %v", err)
	}
	if err := h.local.Do(ctx, "DELETE", "/v1/turns/m1/2/hold", nil, nil); !errors.As(err, &le) || le.Body.Code != "memory_off" {
		t.Fatalf("release = %v", err)
	}
	if err := h.local.Do(ctx, "DELETE", "/v1/turns/m1?since=2026-12-10T14:00:00Z", nil, nil); err != nil {
		t.Fatalf("delete since = %v", err)
	}
	if err := h.local.Do(ctx, "DELETE", "/v1/turns/m1?since=yesterday", nil, nil); !errors.As(err, &le) || le.Status != 400 {
		t.Fatalf("delete since garbage = %v", err)
	}
	if err := h.local.Do(ctx, "DELETE", "/v1/sessions/m1/transcript", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := srv.TranscriptDeletes(); len(got) != 1 || got[0] != reg.Session.ID {
		t.Fatalf("server transcript deletes = %v", got)
	}
	if err := h.local.Do(ctx, "GET", "/v1/search?q=login", nil, nil); !errors.As(err, &le) || le.Status != 501 {
		t.Fatalf("search = %v", err)
	}
	// without session_id the message is the person's
	var m api.Message
	if err := h.local.Do(ctx, "POST", "/v1/messages", api.PostMessageRequest{RoomID: reg.Rooms[0].ID, Kind: api.KindNote, Body: "from the pane"}, &m); err != nil {
		t.Fatal(err)
	}
	if m.Author.SessionID != "" || m.Author.Person != "alice" {
		t.Fatalf("author = %+v", m.Author)
	}
}

func TestResolveSharedProcessPicksLastHook(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	pid := os.Getpid()
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "a", PID: pid})
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "b", PID: pid})
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/a/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	var hs api.HelperSession
	if err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?pids="+strconv.Itoa(pid), nil, &hs); err != nil {
		t.Fatal(err)
	}
	if hs.HarnessSessionID != "a" || !hs.Ambiguous {
		t.Fatalf("resolve = %+v", hs)
	}
}

func TestSocketOverride(t *testing.T) {
	t.Setenv("AGENT_BARCAMP_SOCKET", "/tmp/x/barcamp.sock")
	p, err := DefaultPaths()
	if err != nil || p.Socket != "/tmp/x/barcamp.sock" {
		t.Fatalf("paths = %+v, %v", p, err)
	}
}
