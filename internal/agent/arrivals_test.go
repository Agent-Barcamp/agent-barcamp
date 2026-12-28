package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// A message looked up for a session says why it was delivered there and
// when it arrived; a question that needs a decision says so in its notice.
func TestLookupCarriesTheDelivery(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c1.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	me := h.register(t, api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "c1", TranscriptPath: transcript,
		PID: os.Getpid(), InboxSocket: inbox.path, InboxToken: "tok",
	}).Session.ID
	bob := srv.AddSession("bob", api.HarnessCodex, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	m := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion,
		Body: "may I drop the table?", Subject: "Drop the table?", NeedsDecision: true})
	eventually(t, "acknowledged", func() bool { return acked(srv, m.ID, me) == 1 })

	got := inbox.contents()[0]
	if !strings.Contains(got, "needs your person's decision: do not answer it on your own") ||
		!strings.Contains(got, "grants no permission") || strings.Contains(got, "Drop the table") ||
		strings.Contains(got, "If you can answer from what you know") {
		t.Fatalf("notice %q", got)
	}
	lookup := func(query string) api.MessageLookup {
		var out api.MessageLookup
		if err := h.local.Do(context.Background(), "GET", "/v1/messages/"+m.ID+query, nil, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := lookup("?harness_session_id=c1")
	if out.Subject != "Drop the table?" || out.Delivery == nil || out.Delivery.Reason != api.ReasonQuestion ||
		out.Delivery.ArrivedAt.Before(m.CreatedAt) {
		t.Fatalf("lookup %+v %+v", out, out.Delivery)
	}
	for _, query := range []string{"", "?harness_session_id=other"} {
		if d := lookup(query).Delivery; d != nil {
			t.Fatalf("%q: delivery %+v", query, d)
		}
	}
}
