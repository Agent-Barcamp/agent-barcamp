package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The home page, "Now": what waits for the viewer, what just happened and
// who is around the fire.

// activityItems is how many items "Just happened" shows.
const activityItems = 15

type homePage struct {
	ForYou   []inboxView
	Happened []api.ActivityItem
	Fire     []seat
	// Rooms are the rooms with someone around their fire, to filter by.
	Rooms []api.Room
	// Room is the room the fire is filtered by.
	Room string
}

// inboxView is an inbox item with the key of its answer form.
type inboxView struct {
	api.InboxItem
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

func (w *Web) handleHome(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	ctx := r.Context()
	var (
		p     homePage
		inbox api.Inbox
		act   api.Activity
		rooms []api.Room
	)
	if err := c.do(ctx, "GET", "/api/v1/me/inbox", nil, nil, &inbox); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	for _, it := range inbox.Items {
		p.ForYou = append(p.ForYou, inboxView{InboxItem: it, Key: randomToken()})
	}
	if err := c.do(ctx, "GET", "/api/v1/me/activity", url.Values{"limit": {strconv.Itoa(activityItems)}}, nil, &act); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Happened = act.Items
	if err := c.do(ctx, "GET", "/api/v1/rooms", nil, nil, &rooms); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Room = r.URL.Query().Get("room")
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
	w.render(rw, r, http.StatusOK, "home", "Now", "now", v, p)
}

// handleDismiss puts a question aside ("Later").
func (w *Web) handleDismiss(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/me/inbox/"+url.PathEscape(r.PathValue("id"))+"/dismiss", nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, safeReturn(r.PostFormValue("return"), "/"), http.StatusSeeOther)
}
