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
}

func (w *Web) handleRooms(rw http.ResponseWriter, r *http.Request, v *viewer) {
	var rooms []api.Room
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms", nil, nil, &rooms); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	rows := make([]roomRow, len(rooms))
	for i, room := range rooms {
		rows[i].Room = room
		if room.Online == 0 {
			continue
		}
		presence, err := w.presence(r.Context(), v, room.ID)
		if err != nil {
			w.fail(rw, r, v, err)
			return
		}
		for _, p := range presence {
			if name := who(p.Session.Owner); !slices.Contains(rows[i].People, name) {
				rows[i].People = append(rows[i].People, name)
			}
		}
	}
	w.render(rw, r, http.StatusOK, "rooms", "Rooms", "rooms", v, rows)
}

// presence returns who is connected to a room.
func (w *Web) presence(ctx context.Context, v *viewer, roomID string) ([]api.Presence, error) {
	var presence []api.Presence
	err := w.api(v).do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/presence", nil, nil, &presence)
	return presence, err
}

type roomPage struct {
	Room api.Room
	// Messages are the page of the conversation, oldest first.
	Messages []messageView
	Presence []api.Presence
	// Older is the seq to page back from, or empty on the first page.
	Older   string
	Newest  bool
	PostKey string
	Return  string
	// KeptDays is how long the room keeps messages, 0 when unknown.
	KeptDays int
	// Thread is the thread open beside the conversation.
	Thread *threadPanel
}

// threadPanel is a thread shown beside its room's conversation.
type threadPanel struct {
	Root     string
	Messages []messageView
	PostKey  string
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
	var err error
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
		p.KeptDays = int(math.Round(newest.ExpiresAt.Sub(newest.CreatedAt).Hours() / 24))
		if p.Newest {
			// Viewing the newest messages reads the room.
			if err := c.do(ctx, "POST", base+"/read", nil, api.ReadRequest{Seq: newest.Seq}, nil); err != nil {
				w.fail(rw, r, v, err)
				return
			}
		}
	}
	slices.Reverse(msgs) // a conversation reads from the top
	p.Messages = v.messages(msgs)
	p.PostKey = randomToken()
	p.Return = r.URL.RequestURI()
	if root := r.URL.Query().Get("thread"); root != "" {
		if p.Thread, err = w.thread(ctx, v, id, root); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		if p.Thread == nil {
			w.message(rw, r, v, http.StatusNotFound, "Not found", "This thread does not exist any more.")
			return
		}
	}
	w.renderPage(rw, r, http.StatusOK, "room", page{Title: roomTitle(p.Room), Nav: "rooms", V: v, Data: p,
		Search: searchBox{Room: p.Room.ID, RoomName: roomTitle(p.Room)}})
}

// thread loads a thread of a room, oldest first; nil when it does not
// exist.
func (w *Web) thread(ctx context.Context, v *viewer, roomID, root string) (*threadPanel, error) {
	var msgs []api.Message
	q := url.Values{"thread": {root}, "limit": {"200"}}
	err := w.api(v).do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/messages", q, nil, &msgs)
	if statusOf(err) == http.StatusBadRequest || (err == nil && len(msgs) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slices.Reverse(msgs) // read a thread from its start
	return &threadPanel{Root: root, Messages: v.messages(msgs), PostKey: randomToken()}, nil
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
	var header []string
	if key := r.PostFormValue("key"); key != "" && len(key) <= 100 {
		header = []string{"Idempotency-Key", "web:" + key}
	}
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/messages", nil, req, nil, header...); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	target := "/rooms/" + url.PathEscape(roomID)
	if thread != "" {
		target = threadLink(roomID, thread)
	}
	http.Redirect(rw, r, safeReturn(r.PostFormValue("return"), target), http.StatusSeeOther)
}
