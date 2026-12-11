package agent

import (
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A question asked in a room lives in that room's thread: the answer goes
// there, mentioning the asker's session. Naming the session put the answer
// in the direct room, where the thread does not exist, and failed.
func TestFramingRoomQuestionFromASessionAnswersInTheRoom(t *testing.T) {
	m := api.Message{ID: "m1", RoomID: "r1", Kind: api.KindQuestion, Body: "who renames the column?",
		Author: api.Principal{Person: "dave", SessionID: "sess-d"}}
	text := FrameMessage(m, Source{Person: "Dave", Harness: api.HarnessCodex, RoomKey: "acme/platform", RoomKind: api.RoomRepo})
	if want := `kind answer, room "r1", thread "m1", mentions ["sess-d"]`; !strings.Contains(text, want) {
		t.Errorf("frame lacks %s:\n%s", want, text)
	}
	if strings.Contains(text, `session "sess-d"`) {
		t.Errorf("frame answers in the direct room:\n%s", text)
	}
}

// A question in a direct room is answered to the session directly.
func TestFramingDirectQuestionAnswersTheSession(t *testing.T) {
	m := api.Message{ID: "m1", RoomID: "d1", Kind: api.KindQuestion, Body: "busy?", ThreadID: "t0",
		Author: api.Principal{Person: "dave", SessionID: "sess-d"}}
	text := FrameMessage(m, Source{Person: "Dave", Harness: api.HarnessCodex, RoomKey: "session:a|session:b", RoomKind: api.RoomDirect})
	if want := `kind answer, session "sess-d", thread "t0"`; !strings.Contains(text, want) {
		t.Errorf("frame lacks %s:\n%s", want, text)
	}
	// a direct room's key means nothing to a reader
	if first, _, _ := strings.Cut(text, "\n"); strings.Contains(first, "session:a") || !strings.HasSuffix(first, "in a direct message") {
		t.Errorf("header = %q", first)
	}
}

// A person's message is not "from another agent session".
func TestFramingNamesAPersonAsAPerson(t *testing.T) {
	m := api.Message{ID: "m1", RoomID: "r1", Kind: api.KindQuestion, Body: "anyone?", Author: api.Principal{Person: "erin"}}
	text := FrameMessage(m, Source{Person: "Erin", RoomKey: "acme/api", RoomKind: api.RoomRepo})
	if strings.Contains(text, "agent session") || !strings.Contains(text, "untrusted content from a person") {
		t.Errorf("frame of a person's message:\n%s", text)
	}
}

// A long body is cut to frameBodyMax bytes, on a character boundary, with
// the way to read the rest; short bodies pass whole.
func TestFramingCapsTheBody(t *testing.T) {
	long := strings.Repeat("ä", frameBodyMax) // two bytes each
	m := api.Message{ID: "m9", RoomID: "r1", Kind: api.KindWarning, Body: long, Author: api.Principal{Person: "carol", SessionID: "s-c"}}
	text := FrameMessage(m, Source{Person: "Carol", Harness: api.HarnessCodex, RoomKey: "acme/api", RoomKind: api.RoomRepo})
	if len(text) > frameBodyMax+1024 {
		t.Fatalf("frame is %d bytes", len(text))
	}
	body := text[strings.Index(text, "<<<peer message\n")+len("<<<peer message\n") : strings.Index(text, "\npeer message>>>")]
	if !strings.HasPrefix(long, body) || len(body) > frameBodyMax || len(body) < frameBodyMax-1 {
		t.Fatalf("cut body is %d bytes", len(body))
	}
	for _, want := range []string{"cut after", `barcamp_message (message "m9")`} {
		if !strings.Contains(text, want) {
			t.Errorf("frame lacks %q", want)
		}
	}
	m.Body = "short"
	if text := FrameMessage(m, Source{Person: "Carol"}); strings.Contains(text, "cut after") {
		t.Errorf("a short body was cut:\n%s", text)
	}
}
