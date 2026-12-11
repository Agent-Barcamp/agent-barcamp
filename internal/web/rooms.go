package web

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// roomRow is one room of the room list with the people around its fire.
type roomRow struct {
	api.Room
	People []string
	// Counts shows the unread count: in a room the viewer works in, or
	// in every room when the server does not tell which.
	Counts bool
}

// roomsPage lists the rooms the viewer works in first, then the others
// they may read; Mine is empty and Others holds all when the server does
// not tell which rooms the viewer joined.
type roomsPage struct {
	Mine, Others []roomRow
	// Grouped is set when the server tells which rooms the viewer joined.
	Grouped bool
	// Q filters the rooms by name.
	Q string
}

// listRooms returns the rooms of a scope, most recent first: "all" the
// viewer may read, "joined" those they work in. Servers before scopes
// answer every room to both.
func (w *Web) listRooms(ctx context.Context, v *viewer, scope string) ([]api.Room, error) {
	var rooms []api.Room
	err := w.api(v).do(ctx, "GET", "/api/v1/rooms", url.Values{"scope": {scope}}, nil, &rooms)
	return rooms, err
}

func (w *Web) handleRooms(rw http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	rooms, err := w.listRooms(ctx, v, "all")
	if err != nil {
		w.fail(rw, r, v, err)
		return
	}
	mine, err := w.listRooms(ctx, v, "joined")
	if err != nil {
		w.fail(rw, r, v, err)
		return
	}
	// A server that knows the viewer's rooms marks them joined.
	joined := map[string]bool{}
	for _, room := range mine {
		if room.Joined {
			joined[room.ID] = true
		}
	}
	p := roomsPage{Q: strings.TrimSpace(r.URL.Query().Get("q")), Grouped: len(joined) > 0}
	for _, room := range rooms {
		if p.Q != "" && !strings.Contains(strings.ToLower(roomTitle(room)), strings.ToLower(p.Q)) {
			continue
		}
		row := roomRow{Room: room, Counts: !p.Grouped || joined[room.ID]}
		if room.Online > 0 {
			presence, err := w.presence(ctx, v, room.ID)
			if err != nil {
				w.fail(rw, r, v, err)
				return
			}
			for _, pr := range presence {
				if name := who(pr.Session.Owner); !slices.Contains(row.People, name) {
					row.People = append(row.People, name)
				}
			}
		}
		if joined[room.ID] {
			p.Mine = append(p.Mine, row)
		} else {
			p.Others = append(p.Others, row)
		}
	}
	w.render(rw, r, http.StatusOK, "rooms", "Rooms", "rooms", v, p)
}

// presence returns who is connected to a room.
func (w *Web) presence(ctx context.Context, v *viewer, roomID string) ([]api.Presence, error) {
	var presence []api.Presence
	err := w.api(v).do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/presence", nil, nil, &presence)
	return presence, err
}

// participant is a session in a room that a question can ask.
type participant struct {
	SessionID   string `json:"session_id"`
	SessionName string `json:"session_name"`
	Person      string `json:"person"`
	DisplayName string `json:"display_name,omitempty"`
	// Mine is set for the viewer's own sessions.
	Mine bool `json:"-"`
}

// Name names the participant's person.
func (p participant) Name() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Person
}

// addressees are whom a question from the composer can ask: the people
// with a session in the room, and their sessions.
type addressees struct {
	People   []participant
	Sessions []participant
}

// participants returns whom a question in the room can ask. It asks the
// API's participant list and falls back to who is connected.
func (w *Web) participants(ctx context.Context, v *viewer, roomID string, presence []api.Presence) addressees {
	var list []participant
	if err := w.api(v).do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/participants", nil, nil, &list); err != nil {
		list = nil
		for _, p := range presence {
			list = append(list, participant{SessionID: p.Session.ID, SessionName: p.Session.SessionName,
				Person: p.Session.Owner.Person, DisplayName: p.Session.Owner.DisplayName})
		}
	}
	var a addressees
	seen := map[string]bool{}
	for _, p := range list {
		p.Mine = v.ID.Owns(p.Person)
		if p.Person != "" && !p.Mine && !seen[p.Person] {
			seen[p.Person] = true
			a.People = append(a.People, p)
		}
		a.Sessions = append(a.Sessions, p)
	}
	return a
}

type roomPage struct {
	Room api.Room
	// Messages are the page of the conversation, oldest first.
	Messages []messageView
	Presence []api.Presence
	// Older is the seq to page back from, or empty on the first page.
	Older  string
	Newest bool
	Return string
	// KeptDays is how long the room keeps messages, 0 when unknown.
	KeptDays int
	// Thread is the thread open beside the conversation.
	Thread *threadPanel
	// Unread counts the messages new since the viewer's last visit; the
	// first of them carries the divider.
	Unread int
	// Compose is the composer at the conversation's foot.
	Compose postCtx
	// NewestSeq is the seq of the newest message shown, for live updates.
	NewestSeq int64
}

// threadPanel is a thread shown beside its room's conversation.
type threadPanel struct {
	Root     string
	Messages []messageView
	// Compose is the thread's reply form; a reply answers by default
	// when the thread's first message asks.
	Compose postCtx
}

func (w *Web) handleRoom(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	ctx := r.Context()
	id := r.PathValue("id")
	base := "/api/v1/rooms/" + url.PathEscape(id)
	var p roomPage
	if err := c.do(ctx, "GET", base, nil, nil, &p.Room); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	var err error
	if root := r.URL.Query().Get("thread"); root != "" {
		var moved string
		if p.Thread, moved, err = w.thread(ctx, v, id, root); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		if moved != "" {
			// A link to a reply opens the reply's thread at the reply.
			http.Redirect(rw, r, threadLink(id, moved)+"#t-"+url.PathEscape(root), http.StatusSeeOther)
			return
		}
		if p.Thread == nil {
			w.message(rw, r, v, http.StatusNotFound, "Not found", "This thread does not exist any more.")
			return
		}
	}
	q := url.Values{"limit": {strconv.Itoa(historyPage)}}
	before := r.URL.Query().Get("before")
	if before != "" {
		q.Set("before", before)
	}
	var msgs []api.Message
	if err := c.do(ctx, "GET", base+"/messages", q, nil, &msgs); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if p.Presence, err = w.presence(ctx, v, id); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if len(msgs) == historyPage {
		p.Older = strconv.FormatInt(msgs[len(msgs)-1].Seq, 10)
	}
	p.Newest = before == ""
	if len(msgs) > 0 {
		newest := msgs[0]
		p.NewestSeq = newest.Seq
		p.KeptDays = int(math.Round(newest.ExpiresAt.Sub(newest.CreatedAt).Hours() / 24))
		if p.Newest {
			// The unread count before this visit places the divider.
			if p.Unread, err = w.unread(ctx, v, id); err != nil {
				w.fail(rw, r, v, err)
				return
			}
			// Viewing the newest messages reads the room.
			if err := c.do(ctx, "POST", base+"/read", nil, api.ReadRequest{Seq: newest.Seq}, nil); err != nil {
				w.fail(rw, r, v, err)
				return
			}
		}
	}
	slices.Reverse(msgs) // a conversation reads from the top
	p.Messages = v.messages(msgs)
	markFirstUnread(p.Messages, p.Unread, v)
	w.addRootExcerpts(ctx, v, p.Messages)
	p.Return = r.URL.RequestURI()
	p.Compose = postCtx{Room: id, CSRF: v.CSRF, Key: randomToken(), Ask: w.participants(ctx, v, id, p.Presence)}
	w.renderPage(rw, r, http.StatusOK, "room", page{Title: roomTitle(p.Room), Nav: "rooms", V: v, Data: p, Live: id,
		Search: searchBox{Room: p.Room.ID, RoomName: roomTitle(p.Room)}})
}

// unread returns how many messages of a room are new to the viewer.
func (w *Web) unread(ctx context.Context, v *viewer, roomID string) (int, error) {
	rooms, err := w.listRooms(ctx, v, "all")
	if err != nil {
		return 0, err
	}
	for _, r := range rooms {
		if r.ID == roomID {
			return r.Unread, nil
		}
	}
	return 0, nil
}

// markFirstUnread marks the oldest of the newest n messages others wrote,
// where the divider "new since your last visit" goes.
func markFirstUnread(msgs []messageView, n int, v *viewer) {
	for i := len(msgs) - 1; i >= 0 && n > 0; i-- {
		if v.ID.Owns(msgs[i].Author.Person) {
			continue
		}
		if n--; n == 0 || i == 0 {
			msgs[i].FirstUnread = true
			return
		}
	}
}

// thread loads a thread of a room, oldest first; nil when it does not
// exist. When root is a reply, it returns the reply's thread as moved
// instead, for the page to open that.
func (w *Web) thread(ctx context.Context, v *viewer, roomID, root string) (*threadPanel, string, error) {
	var msgs []api.Message
	q := url.Values{"thread": {root}, "limit": {"200"}}
	err := w.api(v).do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/messages", q, nil, &msgs)
	if statusOf(err) == http.StatusBadRequest || (err == nil && len(msgs) == 0) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	slices.Reverse(msgs) // read a thread from its start
	if first := msgs[0]; first.ID == root && first.ThreadID != "" && first.ThreadID != root {
		return nil, first.ThreadID, nil
	}
	p := &threadPanel{Root: root, Messages: v.messages(msgs),
		Compose: postCtx{Room: roomID, CSRF: v.CSRF, Key: randomToken(), Thread: root, Answer: msgs[0].Kind == api.KindQuestion}}
	return p, "", nil
}

// rootExcerptLookups caps how many thread starts outside the page a room
// page looks up to say what a reply replies to.
const rootExcerptLookups = 10

// addRootExcerpts tells each reply the first words of the message its
// thread starts with: from the page, else from the API's message lookup
// where the server has one.
func (w *Web) addRootExcerpts(ctx context.Context, v *viewer, msgs []messageView) {
	roots := map[string]string{}
	for _, m := range msgs {
		roots[m.ID] = m.Body
	}
	lookups := 0
	for i, m := range msgs {
		if m.ThreadID == "" {
			continue
		}
		body, ok := roots[m.ThreadID]
		if !ok && lookups < rootExcerptLookups {
			lookups++
			var root api.Message
			if err := w.api(v).do(ctx, "GET", "/api/v1/messages/"+url.PathEscape(m.ThreadID), nil, nil, &root); err == nil {
				body = root.Body
			}
			roots[m.ThreadID] = body
		}
		msgs[i].RootExcerpt = excerpt(plain(body), 8)
	}
}

// excerpt returns the first words of a text, with an ellipsis when cut.
func excerpt(s string, words int) string {
	f := strings.Fields(s)
	if len(f) <= words {
		return strings.Join(f, " ")
	}
	return strings.Join(f[:words], " ") + "…"
}

func roomTitle(r api.Room) string {
	if r.Title != "" {
		return r.Title
	}
	return roomName(r.Kind, r.Key)
}

// handlePresence renders who is connected, for htmx to poll.
func (w *Web) handlePresence(rw http.ResponseWriter, r *http.Request, v *viewer) {
	presence, err := w.presence(r.Context(), v, r.PathValue("id"))
	if err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	w.execute(rw, r, http.StatusOK, "room", "presence", presence)
}

// handlePost posts as the signed-in person and goes back to the room, the
// thread or the page the form names. The form's key makes a resubmitted
// form return the first message instead of posting twice.
func (w *Web) handlePost(rw http.ResponseWriter, r *http.Request, v *viewer) {
	roomID := r.PathValue("id")
	thread := r.PostFormValue("thread")
	req := api.PostMessageRequest{
		RoomID: roomID, Kind: api.MessageKind(r.PostFormValue("kind")),
		Body: strings.ReplaceAll(r.PostFormValue("body"), "\r\n", "\n"), ThreadID: thread,
	}
	_ = r.ParseForm()
	for _, m := range r.PostForm["mention"] {
		if m = strings.TrimSpace(m); m != "" && !slices.Contains(req.Mentions, m) {
			req.Mentions = append(req.Mentions, m)
		}
	}
	back := safeReturn(r.PostFormValue("return"), "/rooms/"+url.PathEscape(roomID))
	if req.Kind == api.KindQuestion && thread == "" && len(req.Mentions) == 0 {
		// Nobody would get a question that names nobody.
		w.render(rw, r, http.StatusBadRequest, "message", "Choose whom to ask", "", v, messagePage{
			Heading: "Choose whom to ask",
			Text: "An Ask reaches only the people and sessions it names. Nothing was sent: go back, tick whom to ask, " +
				"or send it as a note that wakes nobody.",
			Draft: req.Body, Back: back, BackText: "Back to the room",
		})
		return
	}
	var header []string
	if key := r.PostFormValue("key"); key != "" && len(key) <= 100 {
		header = []string{"Idempotency-Key", "web:" + key}
	}
	var posted api.Message
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/messages", nil, req, &posted, header...); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	target := "/rooms/" + url.PathEscape(roomID)
	if thread != "" {
		// The server may have moved a reply to a reply into the first
		// message's thread.
		if posted.ThreadID != "" {
			thread = posted.ThreadID
		}
		target = threadLink(roomID, thread)
	}
	target = safeReturn(r.PostFormValue("return"), target)
	if r.PostFormValue("then") == "answered" && thread != "" {
		// Now says where the answer went.
		target = addQuery(target, "answered", thread, "in", roomID)
	}
	http.Redirect(rw, r, target, http.StatusSeeOther)
}

// addQuery adds key and value pairs to the query of a path on this site.
func addQuery(path string, kv ...string) string {
	u, err := url.Parse(path)
	if err != nil {
		return path
	}
	q := u.Query()
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	u.RawQuery = q.Encode()
	return u.String()
}
