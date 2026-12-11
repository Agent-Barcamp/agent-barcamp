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

// inboxLocked is person's inbox, newest first.
func (s *Server) inboxLocked(person string) []InboxItem {
	mine := map[string]bool{}
	for id, sess := range s.sessions {
		if sess.Owner.Person == person {
			mine[id] = true
		}
	}
	answered := map[string]bool{}
	for _, m := range s.messages {
		if m.Kind == api.KindAnswer && m.ThreadID != "" && m.Author.Person == person {
			answered[m.ThreadID] = true
		}
	}
	items := []InboxItem{}
	for _, m := range s.messages {
		thread := m.ThreadID
		if thread == "" {
			thread = m.ID
		}
		if m.Kind != api.KindQuestion || m.Author.Person == person || answered[thread] || s.dismissed[person][m.ID] {
			continue
		}
		room := s.rooms[m.RoomID]
		to := ""
		for id := range s.members[m.RoomID] {
			if mine[id] && room.Kind == api.RoomDirect {
				to = id
			}
		}
		for _, id := range m.Mentions {
			if mine[id] {
				to = id
			}
		}
		if to == "" && !slices.Contains(m.Mentions, person) {
			continue
		}
		author := &InboxAuthor{Person: m.Author.Person, DisplayName: m.Author.DisplayName, SessionID: m.Author.SessionID}
		if sess, ok := s.sessions[m.Author.SessionID]; ok {
			author.SessionName = sessionName(sess)
		}
		items = append(items, InboxItem{
			ID: m.ID, Type: InboxQuestion, CreatedAt: m.CreatedAt,
			Room:     &InboxRoom{ID: room.ID, Kind: room.Kind, Key: room.Key},
			ThreadID: thread, Author: author, Body: m.Body, ToSessionID: to,
		})
	}
	for key := range s.quarantined {
		sessionID, seqText, _ := strings.Cut(key, "/")
		id := "turn:" + sessionID + ":" + seqText
		if !mine[sessionID] {
			continue
		}
		seq, _ := strconv.ParseInt(seqText, 10, 64)
		items = append(items, InboxItem{
			ID: id, Type: InboxHeldTurn, CreatedAt: s.heldAt[key],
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
		n := len(s.inboxLocked(person))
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
		items := s.inboxLocked(c.person)
		writeJSON(w, 200, Inbox{Items: items, Count: len(items)})
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "dismiss":
		if strings.HasPrefix(parts[2], "turn:") {
			writeError(w, 400, "bad_request", "a held turn leaves the inbox when it is released or deleted")
			return
		}
		if s.dismissed[c.person] == nil {
			s.dismissed[c.person] = map[string]bool{}
		}
		s.dismissed[c.person][parts[2]] = true
		s.inboxChangedLocked()
		w.WriteHeader(204)
	default:
		writeError(w, 404, "not_found", r.Method+" "+r.URL.Path)
	}
}
