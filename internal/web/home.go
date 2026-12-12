package web

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The home page, "Now": what waits for the viewer, what just happened and
// who is around the fire.

// Sizes of "Just happened".
const (
	// activityItems is how many items it shows.
	activityItems = 15
	// activityRead is how many items it reads to fold runs into, the
	// API's most.
	activityRead = 100
)

type homePage struct {
	ForYou []inboxView
	// Aside are the items the viewer put aside, to take back.
	Aside    []inboxView
	Happened []feedItem
	// AllRooms widens Just happened from the viewer's rooms to every room
	// they may read.
	AllRooms bool
	Fire     []seat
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

// inboxEntry is an item of the API's inbox. Reason says why it is there:
// "asked_you", "unanswered" (a question to one of the viewer's sessions
// that waited too long) or "held"; empty from servers that do not tell.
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

// inboxView is an inbox item with the key of its answer form.
type inboxView struct {
	inboxEntry
	Key string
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

// feedItem is an entry of Just happened, standing for More similar ones
// that were folded into it.
type feedItem struct {
	api.ActivityItem
	More int
}

// foldKey groups the routine items of one person: their notes, and the
// endings of their sessions. Questions, warnings and answers never fold.
func foldKey(it api.ActivityItem) string {
	switch {
	case it.Type == api.ActivitySessionEnded:
		return "ended\x00" + it.Author.Person
	case it.Kind == api.KindNote:
		return "note\x00" + it.Author.Person
	}
	return ""
}

// activityRank puts what may need the viewer first.
func activityRank(it api.ActivityItem) int {
	switch {
	case it.Kind == api.KindWarning || it.Kind == api.KindQuestion:
		return 0
	case it.Kind == api.KindAnswer:
		return 1
	case it.Type == api.ActivitySessionEnded:
		return 3
	}
	return 2
}

// fold folds the routine items of a person into their newest, puts
// warnings and questions first and keeps n.
func fold(items []api.ActivityItem, n int) []feedItem {
	var out []feedItem
	at := map[string]int{}
	for _, it := range items {
		if k := foldKey(it); k != "" {
			if i, ok := at[k]; ok {
				out[i].More++
				continue
			}
			at[k] = len(out)
		}
		out = append(out, feedItem{ActivityItem: it})
	}
	slices.SortStableFunc(out, func(a, b feedItem) int {
		return cmp.Compare(activityRank(a.ActivityItem), activityRank(b.ActivityItem))
	})
	return out[:min(n, len(out))]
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
		p.ForYou = append(p.ForYou, inboxView{inboxEntry: it, Key: randomToken()})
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
	if err := c.do(ctx, "GET", "/api/v1/me/activity", url.Values{"limit": {strconv.Itoa(activityRead)}, "scope": {scope}}, nil, &act); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Happened = fold(act.Items, activityItems)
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
	case q.Get("answered") != "":
		st.Text = "Your answer is posted."
		st.Link = threadLink(q.Get("in"), q.Get("answered"))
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
