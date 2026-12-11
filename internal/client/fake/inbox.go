package fake

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// inboxCap is the most items GET /api/v1/me/inbox returns.
const inboxCap = 50

// Inbox item types.
const (
	InboxQuestion = "question"
	InboxHeldTurn = "held_turn"
)

// InboxRoom is the room of an inbox item.
type InboxRoom struct {
	ID   string       `json:"id"`
	Kind api.RoomKind `json:"kind"`
	Key  string       `json:"key"`
}

// InboxAuthor is who asked a question, with the asking session's name.
type InboxAuthor struct {
	Person      string `json:"person"`
	DisplayName string `json:"display_name,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	SessionName string `json:"session_name,omitempty"`
}

// InboxItem is one thing that waits for a person: a question that asks
// them or one of their sessions, or a held turn of one of their sessions.
type InboxItem struct {
	ID          string       `json:"id"`
	Type        string       `json:"type"`
	CreatedAt   time.Time    `json:"created_at"`
	Reason      string       `json:"reason,omitempty"`
	DismissedAt *time.Time   `json:"dismissed_at,omitempty"`
	Room        *InboxRoom   `json:"room,omitempty"`
	ThreadID    string       `json:"thread_id,omitempty"`
	Author      *InboxAuthor `json:"author,omitempty"`
	Body        string       `json:"body,omitempty"`
	ToSessionID string       `json:"to_session_id,omitempty"`
	SessionID   string       `json:"session_id,omitempty"`
	TurnSeq     int64        `json:"turn_seq,omitempty"`
	Rules       []string     `json:"rules,omitempty"`
}

// Inbox is the answer of GET /api/v1/me/inbox.
type Inbox struct {
	Items []InboxItem `json:"items"`
	Count int         `json:"count"`
}

// InboxReads counts the reads of GET /api/v1/me/inbox.
func (s *Server) InboxReads() int { s.mu.Lock(); defer s.mu.Unlock(); return s.inboxReads }

// ForgetEvents drops the events so far, so a new stream replays none of
// them, as one past the real server's replay window would.
func (s *Server) ForgetEvents() { s.mu.Lock(); s.events = nil; s.mu.Unlock() }

// Rooms returns every room.
func (s *Server) Rooms() []api.Room {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.Room
	for id := range s.rooms {
		out = append(out, s.roomLocked(id))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Dismissals returns the inbox items person dismissed.
func (s *Server) Dismissals(person string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id := range s.dismissed[person] {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// sessionName names a session as people read it: what it works on, else
// its branch, else the start of its id.
func sessionName(sess *api.Session) string {
	for _, name := range []string{"working_on", "branch"} {
		for _, a := range sess.Attributes {
			if a.Name == name && a.Value != "" {
				return a.Value
			}
		}
	}
	return sess.ID[:min(len(sess.ID), 8)]
}

// SetEscalateAfter sets how long a question that asks only one of a
// person's sessions stays out of the person's inbox, as the real server's
// ten minutes (api.EscalateAfter) do. The fake's default is 0: such
// questions reach the inbox at once.
func (s *Server) SetEscalateAfter(d time.Duration) { s.mu.Lock(); s.escalateAfter = d; s.mu.Unlock() }

// inboxScope selects an inbox as the real server's query parameters do.
type inboxScope struct {
	// session lets in every question that asks this session.
	session string
	// dismissed lists the dismissed questions instead.
	dismissed bool
}

// answeredLocked reports whether a question has an answer after it in its
// thread by someone other than its asker.
func (s *Server) answeredLocked(q *api.Message) bool {
	thread := q.ThreadID
	if thread == "" {
		thread = q.ID
	}
	for _, m := range s.messages {
		if m.Kind == api.KindAnswer && m.ThreadID == thread && m.Seq > q.Seq && m.Author.Person != q.Author.Person {
			return true
		}
	}
	return false
}

// inboxLocked is person's inbox, newest first.
func (s *Server) inboxLocked(person string, scope inboxScope) []InboxItem {
	mine := map[string]bool{}
	for id, sess := range s.sessions {
		if sess.Owner.Person == person {
			mine[id] = true
		}
	}
	now := time.Now()
	items := []InboxItem{}
	for _, m := range s.messages {
		thread := m.ThreadID
		if thread == "" {
			thread = m.ID
		}
		dismissedAt, dismissed := s.dismissed[person][m.ID]
		if m.Kind != api.KindQuestion || m.Author.Person == person || s.answeredLocked(m) || dismissed != scope.dismissed {
			continue
		}
		room := s.rooms[m.RoomID]
		asks := func(session string) bool {
			return (room.Kind == api.RoomDirect && s.members[m.RoomID][session]) || slices.Contains(m.Mentions, session)
		}
		to := ""
		for id := range mine {
			if asks(id) {
				to = id
			}
		}
		reason := api.ReasonAskedYou
		switch {
		case slices.Contains(m.Mentions, person):
		case to == "":
			continue
		case now.Sub(m.CreatedAt) >= s.escalateAfter:
			reason = api.ReasonUnanswered
		case scope.session != "" && mine[scope.session] && asks(scope.session):
			reason = api.ReasonAskedSession
		default:
			continue
		}
		author := &InboxAuthor{Person: m.Author.Person, DisplayName: m.Author.DisplayName, SessionID: m.Author.SessionID}
		if sess, ok := s.sessions[m.Author.SessionID]; ok {
			author.SessionName = sessionName(sess)
		}
		item := InboxItem{
			ID: m.ID, Type: InboxQuestion, CreatedAt: m.CreatedAt, Reason: reason,
			Room:     &InboxRoom{ID: room.ID, Kind: room.Kind, Key: room.Key},
			ThreadID: thread, Author: author, Body: m.Body, ToSessionID: to,
		}
		if dismissed {
			item.DismissedAt = &dismissedAt
		}
		items = append(items, item)
	}
	for key := range s.quarantined {
		if scope.dismissed {
			break
		}
		sessionID, seqText, _ := strings.Cut(key, "/")
		id := "turn:" + sessionID + ":" + seqText
		if !mine[sessionID] {
			continue
		}
		seq, _ := strconv.ParseInt(seqText, 10, 64)
		items = append(items, InboxItem{
			ID: id, Type: InboxHeldTurn, CreatedAt: s.heldAt[key], Reason: api.ReasonHeld,
			SessionID: sessionID, TurnSeq: seq, Rules: []string{"possible-secret"},
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.After(items[j].CreatedAt)
		}
		return items[i].ID > items[j].ID
	})
	if len(items) > inboxCap {
		items = items[:inboxCap]
	}
	return items
}

// inboxChangedLocked tells each person whose inbox size changed, as the
// real server's inbox.changed events do.
func (s *Server) inboxChangedLocked() {
	people := map[string]bool{}
	for _, ws := range s.workstations {
		people[ws.person] = true
	}
	for person := range people {
		n := len(s.inboxLocked(person, inboxScope{}))
		if n == s.inboxCounts[person] {
			continue
		}
		s.inboxCounts[person] = n
		s.seq++
		s.inboxPerson[s.seq] = person
		s.emitLocked(api.Event{Seq: s.seq, Type: api.EventInboxChanged, At: time.Now().UTC(), Count: &n})
	}
}

// serveInboxLocked answers the person's inbox endpoints.
func (s *Server) serveInboxLocked(w http.ResponseWriter, r *http.Request, c caller, parts []string) {
	switch {
	case r.Method == "GET" && len(parts) == 2:
		s.inboxReads++
		q := r.URL.Query()
		items := s.inboxLocked(c.person, inboxScope{session: q.Get("session"), dismissed: q.Get("dismissed") == "1"})
		writeJSON(w, 200, Inbox{Items: items, Count: len(items)})
	case r.Method == "POST" && len(parts) == 4 && (parts[3] == "dismiss" || parts[3] == "restore"):
		if strings.HasPrefix(parts[2], "turn:") {
			writeError(w, 400, "bad_request", "a held turn leaves the inbox when it is released or deleted")
			return
		}
		if s.dismissed[c.person] == nil {
			s.dismissed[c.person] = map[string]time.Time{}
		}
		if parts[3] == "dismiss" {
			if _, ok := s.dismissed[c.person][parts[2]]; !ok {
				s.dismissed[c.person][parts[2]] = time.Now().UTC()
			}
		} else {
			delete(s.dismissed[c.person], parts[2])
		}
		s.inboxChangedLocked()
		w.WriteHeader(204)
	default:
		writeError(w, 404, "not_found", r.Method+" "+r.URL.Path)
	}
}
