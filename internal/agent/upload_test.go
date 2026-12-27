package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// longTurn writes a finished turn of 1 prompt and 9 replies of 1 KiB each.
func (h *memHelper) longTurn(t *testing.T) {
	t.Helper()
	h.tr.prompt("a long turn")
	for i := range 9 {
		h.tr.reply(fmt.Sprintf("reply %d <&> %s", i, strings.Repeat("x", 1<<10)))
	}
	h.tr.end()
	h.stop(t)
}

func smallBatches(c *Config) { c.UploadBatchSize = 4 << 10 }

func TestUploadSplitsLargeTurn(t *testing.T) {
	srv := fake.New(t)
	srv.LimitTurnSize(5 << 10)
	h := startMemHelper(t, srv, time.Millisecond, smallBatches)
	h.longTurn(t)
	eventually(t, "the whole turn", func() bool {
		turns := srv.Turns(h.reg.Session.ID)
		return len(turns) == 1 && len(turns[0].Entries) >= 10
	})
	if n := len(srv.Uploads()); n < 2 {
		t.Fatalf("%d uploads, want several", n)
	}
	text := uploaded(srv, h.reg.Session.ID)[1]
	at := strings.Index(text, "a long turn")
	for i := range 9 {
		next := strings.Index(text, fmt.Sprintf("reply %d <&>", i))
		if next <= at {
			t.Fatalf("reply %d is missing or out of order", i)
		}
		at = next
	}
	eventually(t, "up to date", func() bool { return h.status(t).State == api.MemoryOK && h.status(t).Queued == 0 })
}

func TestUploadResumesAfterFailedBatch(t *testing.T) {
	srv := fake.New(t)
	srv.OnUpload(func(n int) int {
		if n == 2 {
			return 503
		}
		return 0
	})
	h := startMemHelper(t, srv, time.Millisecond, smallBatches)
	h.longTurn(t)
	eventually(t, "up to date", func() bool {
		return h.status(t).State == api.MemoryOK && h.status(t).Queued == 0 && len(srv.Turns(h.reg.Session.ID)) == 1
	})
	if n := strings.Count(uploaded(srv, h.reg.Session.ID)[1], "reply "); n != 9 {
		t.Fatalf("%d replies stored, want 9", n)
	}
}

// A turn of which only some batches arrived is on the server, so deleting
// it deletes it there too.
func TestDeletePartlyUploadedTurn(t *testing.T) {
	srv := fake.New(t)
	srv.OnUpload(func(n int) int {
		if n > 1 {
			return 400
		}
		return 0
	})
	h := startMemHelper(t, srv, time.Millisecond, smallBatches)
	h.longTurn(t)
	eventually(t, "the failed state", func() bool { return h.status(t).State == api.MemoryFailed })
	h.do(t, "DELETE", "/v1/turns/m1/1", nil)
	if turns := srv.Turns(h.reg.Session.ID); len(turns) != 0 {
		t.Fatalf("the server keeps %d entries of the deleted turn", len(turns[0].Entries))
	}
	if turns := h.turns(t); len(turns) != 0 {
		t.Fatalf("turns = %+v", turns)
	}
}

// The same when the person deletes it while a batch that then fails is on
// its way.
func TestDeleteTurnDuringFailingUpload(t *testing.T) {
	srv := fake.New(t)
	second, deleted := make(chan struct{}), make(chan struct{})
	srv.OnUpload(func(n int) int {
		if n == 1 {
			return 0
		}
		if n == 2 {
			close(second)
			<-deleted
		}
		return 503
	})
	h := startMemHelper(t, srv, time.Millisecond, smallBatches)
	h.longTurn(t)
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		close(deleted)
		t.Fatal("no second batch")
	}
	h.do(t, "DELETE", "/v1/turns/m1/1", nil)
	close(deleted)
	eventually(t, "the deletion on the server", func() bool { return len(srv.Turns(h.reg.Session.ID)) == 0 })
	eventually(t, "the turn to leave the queue", func() bool { return len(h.turns(t)) == 0 })
}

// The server forgets the deliveries of a deleted message, so the helper
// acknowledges once and gives up.
func TestAckOfUnknownDeliveryIsFinal(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c1.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	reg := h.register(t, api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "c1", TranscriptPath: transcript,
		PID: os.Getpid(), InboxSocket: inbox.path, InboxToken: "tok",
	})
	bob := srv.AddSession("bob", api.HarnessCodex, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	inbox.mu.Lock()
	inbox.hold = true
	inbox.mu.Unlock()
	m := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "gone soon"})
	eventually(t, "the message in the inbox", func() bool { return inbox.count(MessageMarker(m.ID)) == 1 })
	srv.Retract(m.ID)
	inbox.release()
	eventually(t, "the acknowledgement", func() bool { return acked(srv, m.ID, reg.Session.ID) > 0 })
	time.Sleep(200 * time.Millisecond) // 20 ticks
	if n := acked(srv, m.ID, reg.Session.ID); n != 1 {
		t.Fatalf("acknowledged %d times, want once", n)
	}
}

// Reading a session's turns passes the server's answer on whole, however
// large the turns are.
func TestReadLargeTurns(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Hour, nil)
	path := "/sessions/" + h.reg.Session.ID + "/turns"
	const size = 17 << 20
	if err := h.agent.serverClient().Do(context.Background(), "PUT", "/api/v1"+path+"/1", api.UploadTurnRequest{TurnSeq: 1,
		Entries: []api.TranscriptEntry{{Key: "k", Role: "tool", Content: strings.Repeat("x", size)}}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	var turns []api.Turn
	if err := h.local.Do(context.Background(), "GET", "/v1"+path, nil, &turns); err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || len(turns[0].Entries) != 1 || len(turns[0].Entries[0].Content) != size {
		t.Fatalf("%d turns, cut or missing entries", len(turns))
	}
}
