package web

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// The home page, "Now": what waits for the viewer, what just happened and
// who is around the fire.

// activityItems is how many messages "Just happened" lists.
const activityItems = 15

type homePage struct {
	ForYou []inboxView
	// Aside are the items the viewer put aside, to take back.
	Aside    []inboxView
	Happened []activityRow
	// AllRooms widens Just happened from the viewer's rooms to every room
	// they may read.
	AllRooms bool
	Fire     []seat
	// Stopped counts the stopped sessions the viewer may read, of all
	// time.
	Stopped int
	// Rooms are the rooms with someone around their fire, to filter by.
	Rooms []api.Room
	// Room is the room the fire is filtered by.
	Room string
	// Status says what the last action did, with links onward.
	Status *homeStatus
	// FirstRun shows how to connect an agent, for someone without a
	// workstation; Server is this server's address for the sign-in.
	FirstRun bool
	Server   string
}

// homeStatus is the notice after answering, putting aside or taking back.
type homeStatus struct {
	Text string
	// Room and Thread lead to where the question is.
	RoomName, Link string
	// Undo takes a put-aside item back.
	Undo string
}

// finding is where the server's scan found a secret in a held turn. Hint
// is a masked excerpt, never the secret.
type finding struct {
	Rule     string `json:"rule"`
	EntryKey string `json:"entry_key"`
	Line     int    `json:"line"`
	Start    int    `json:"start"`
	End      int    `json:"end"`
	Hint     string `json:"hint"`
}

type inboxEntry struct {
	api.InboxItem
	Reason   string    `json:"reason,omitempty"`
	Findings []finding `json:"findings,omitempty"`
}

// inbox is the API's inbox answer with those fields.
type inbox struct {
	Items []inboxEntry `json:"items"`
	Count int          `json:"count"`
}

// inboxView adds links to the API item.
type inboxView struct {
	inboxEntry
}

// ReviewLink opens a held turn on its session's page.
func (i inboxView) ReviewLink() string {
	seq := strconv.FormatInt(i.TurnSeq, 10)
	return "/sessions/" + url.PathEscape(i.SessionID) + "?turn=" + seq + "#turn-" + seq
}

// seat is a connected session and the rooms it is in.
type seat struct {
	api.Presence
	Rooms []api.Room
}

// activityRow is the one line of a message in Just happened.
type activityRow struct {
	api.ActivityItem
	// Sent says that the viewer or a session of theirs wrote it, also to
	// another of their sessions; all else they received.
	Sent bool
}

// Link opens the message in its thread.
func (a activityRow) Link() string {
	return messageLink(a.Room.ID, a.ThreadID, a.ID)
}

// Title is the subject, else the start of the text's first line, as typed
// where that line is only markup.
func (a activityRow) Title() string {
	return cmp.Or(a.Subject, transcript.Ellipsis(cmp.Or(plain(a.Excerpt), a.Excerpt), api.MaxSubject))
}

func (w *Web) handleHome(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	ctx := r.Context()
	q := r.URL.Query()
	var (
		p     homePage
		in    inbox
		act   api.Activity
		rooms []api.Room
	)
	if err := c.do(ctx, "GET", "/api/v1/me/inbox", nil, nil, &in); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	active := map[string]bool{}
	for _, it := range in.Items {
		active[it.ID] = true
		p.ForYou = append(p.ForYou, inboxView{inboxEntry: it})
	}
	// Servers before dismissed lists answer with the inbox itself; what is
	// still on the list is not put aside.
	var aside inbox
	if err := c.do(ctx, "GET", "/api/v1/me/inbox", url.Values{"dismissed": {"1"}}, nil, &aside); err == nil {
		for _, it := range aside.Items {
			if !active[it.ID] {
				p.Aside = append(p.Aside, inboxView{inboxEntry: it})
			}
		}
	}
	p.AllRooms = q.Get("scope") == "all"
	scope := "joined"
	if p.AllRooms {
		scope = "all"
	}
	aq := url.Values{"type": {api.ActivityMessage}, "limit": {strconv.Itoa(activityItems)}, "scope": {scope}}
	if err := c.do(ctx, "GET", "/api/v1/me/activity", aq, nil, &act); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	for _, it := range act.Items {
		p.Happened = append(p.Happened, activityRow{ActivityItem: it, Sent: it.Author.Person == v.ID.Person})
	}
	if err := c.do(ctx, "GET", "/api/v1/rooms", url.Values{"scope": {"all"}}, nil, &rooms); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Room = q.Get("room")
	bySession := map[string]int{}
	for _, room := range rooms {
		// direct rooms have nobody new around their fire
		if room.Online == 0 || room.Kind == api.RoomDirect {
			continue
		}
		p.Rooms = append(p.Rooms, room)
		if p.Room != "" && room.ID != p.Room {
			continue
		}
		presence, err := w.presence(ctx, v, room.ID)
		if err != nil {
			w.fail(rw, r, v, err)
			return
		}
		for _, pr := range presence {
			i, ok := bySession[pr.Session.ID]
			if !ok {
				i = len(p.Fire)
				bySession[pr.Session.ID] = i
				p.Fire = append(p.Fire, seat{Presence: pr})
			}
			p.Fire[i].Rooms = append(p.Fire[i].Rooms, room)
		}
	}
	// busy first, then the most recently seen
	slices.SortStableFunc(p.Fire, func(a, b seat) int {
		if (a.Session.State == api.StateBusy) != (b.Session.State == api.StateBusy) {
			if a.Session.State == api.StateBusy {
				return -1
			}
			return 1
		}
		return b.LastSeen.Compare(a.LastSeen)
	})
	// a room's fire goes without: sessions are not counted by room
	if p.Room == "" {
		var stopped api.SessionCount
		if err := c.do(ctx, "GET", "/api/v1/sessions/count", url.Values{"state": {string(api.StateEnded)}}, nil, &stopped); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		p.Stopped = stopped.Count
	}
	var workstations []api.Workstation
	if err := c.do(ctx, "GET", "/api/v1/workstations", nil, nil, &workstations); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.FirstRun = len(workstations) == 0
	p.Server = "https://" + r.Host
	p.Status = w.homeStatus(r, v, q)
	title := "Now"
	if n := len(p.ForYou); n > 0 {
		title = "(" + strconv.Itoa(n) + ") Now"
	}
	w.render(rw, r, http.StatusOK, "home", title, "now", v, p)
}

// homeStatus reads the outcome of the last action from the address.
func (w *Web) homeStatus(r *http.Request, v *viewer, q url.Values) *homeStatus {
	var st homeStatus
	switch {
	case q.Get("aside") != "":
		st.Text = "Put aside. The question stays in its room."
		st.Undo = q.Get("aside")
		if t := q.Get("thread"); t != "" {
			st.Link = threadLink(q.Get("in"), t)
		}
	case q.Get("restored") != "":
		st.Text = "Back on your list."
	default:
		return nil
	}
	if in := q.Get("in"); in != "" && st.Link != "" {
		var room api.Room
		if err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(in), nil, nil, &room); err != nil {
			st.Link = ""
		} else {
			st.RoomName = roomTitle(room)
		}
	}
	return &st
}

// handleDismiss puts a question aside ("Put aside").
func (w *Web) handleDismiss(rw http.ResponseWriter, r *http.Request, v *viewer) {
	id := r.PathValue("id")
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/me/inbox/"+url.PathEscape(id)+"/dismiss", nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	target := addQuery(safeReturn(r.PostFormValue("return"), "/"), "aside", id)
	if room, thread := r.PostFormValue("in"), r.PostFormValue("thread"); room != "" && thread != "" {
		target = addQuery(target, "in", room, "thread", thread)
	}
	http.Redirect(rw, r, target, http.StatusSeeOther)
}

// handleRestore takes a put-aside question back onto the list.
func (w *Web) handleRestore(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/me/inbox/"+url.PathEscape(r.PathValue("id"))+"/restore", nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/?restored=1", http.StatusSeeOther)
}
