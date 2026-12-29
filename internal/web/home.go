package web

import (
	"cmp"
	"context"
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

// fireSessions bounds the sessions online that Now looks at.
const fireSessions = 200

type homePage struct {
	ForYou []inboxView
	// Aside are the items the viewer put aside, to take back.
	Aside    []inboxView
	Happened []activityRow
	// All widens Just happened from what is the viewer's to all they may
	// read; More says, where nothing is theirs, that there is something
	// else.
	All, More bool
	Fire      []api.Presence
	// Stopped counts the stopped sessions the viewer may read, of all
	// time.
	Stopped int
	// Repos are the repositories with someone around their fire, to filter
	// by, and Repo the one the fire is filtered by.
	Repos []string
	Repo  string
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
	// Link leads to where the question is.
	Link string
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

// Link opens a question in its thread.
func (i inboxView) Link() string { return messageLink(cmp.Or(i.ThreadID, i.ID)) }

// About is what a question is about.
func (i inboxView) About() *api.Scope {
	return subjectOf(i.InboxItem.About, i.Room)
}

// ReviewLink opens a held turn on its session's page.
func (i inboxView) ReviewLink() string {
	seq := strconv.FormatInt(i.TurnSeq, 10)
	return "/sessions/" + url.PathEscape(i.SessionID) + "?turn=" + seq + "#turn-" + seq
}

// activityRow is the one line of a message in Just happened.
type activityRow struct {
	api.ActivityItem
	// Sent says that the viewer or a session of theirs wrote it, also to
	// another of their sessions; all else they received.
	Sent bool
}

// Link opens the message in its thread.
func (a activityRow) Link() string { return messageLink(a.ID) }

// About is what the message is about.
func (a activityRow) About() *api.Scope {
	return subjectOf(a.ActivityItem.About, a.Room)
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
		p   homePage
		in  inbox
		act api.Activity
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
	p.All = q.Get("scope") == "all"
	scope := "joined"
	if p.All {
		scope = "all"
	}
	activity := func(scope string, limit int) (err error) {
		aq := url.Values{"type": {api.ActivityMessage}, "limit": {strconv.Itoa(limit)}, "scope": {scope}}
		return c.do(ctx, "GET", "/api/v1/me/activity", aq, nil, &act)
	}
	if err := activity(scope, activityItems); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if !p.All && len(act.Items) == 0 {
		if err := activity("all", 1); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		p.More, act.Items = len(act.Items) > 0, nil
	}
	for _, it := range act.Items {
		p.Happened = append(p.Happened, activityRow{ActivityItem: it, Sent: it.Author.Person == v.ID.Person})
	}
	p.Repo = q.Get("repo")
	var err error
	if p.Fire, p.Repos, err = w.fire(ctx, v); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if p.Repo != "" {
		p.Fire = slices.DeleteFunc(p.Fire, func(x api.Presence) bool { return x.Session.Repo != p.Repo })
	}
	// busy first, then the most recently seen
	slices.SortStableFunc(p.Fire, func(a, b api.Presence) int {
		if (a.Session.State == api.StateBusy) != (b.Session.State == api.StateBusy) {
			if a.Session.State == api.StateBusy {
				return -1
			}
			return 1
		}
		return b.LastSeen.Compare(a.LastSeen)
	})
	// one repository's fire goes without
	if p.Repo == "" {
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
	p.Status = homeStatusOf(q)
	title := "Now"
	if n := len(p.ForYou); n > 0 {
		title = "(" + strconv.Itoa(n) + ") Now"
	}
	w.render(rw, r, http.StatusOK, "home", title, "now", v, p)
}

// homeStatus reads the outcome of the last action from the address.
func homeStatusOf(q url.Values) *homeStatus {
	switch {
	case q.Get("aside") != "":
		st := &homeStatus{Text: "Put aside. The question stays in its thread.", Undo: q.Get("aside")}
		if t := q.Get("thread"); t != "" {
			st.Link = messageLink(t)
		}
		return st
	case q.Get("restored") != "":
		return &homeStatus{Text: "Back on your list."}
	}
	return nil
}

// fire returns who is connected, around the fire of which repositories.
// The server's presence of a repository says who shows up there; the
// sessions online only say which repositories to ask about.
func (w *Web) fire(ctx context.Context, v *viewer) ([]api.Presence, []string, error) {
	var online []api.Session
	q := url.Values{"state": {string(api.StateBusy), string(api.StateIdle)}, "limit": {strconv.Itoa(fireSessions)}}
	if err := w.api(v).do(ctx, "GET", "/api/v1/sessions", q, nil, &online); err != nil {
		return nil, nil, err
	}
	at := map[string]string{}
	var repos []string
	for _, s := range online {
		if s.Repo != "" {
			at[s.ID] = s.Repo
			repos = append(repos, s.Repo)
		}
	}
	slices.Sort(repos)
	var (
		fire []api.Presence
		lit  []string
	)
	for _, repo := range slices.Compact(repos) {
		presence, err := w.presence(ctx, v, url.Values{"repo": {repo}})
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, pr := range presence {
			// those who only hold something here are seated at their own
			if at[pr.Session.ID] != repo {
				continue
			}
			fire = append(fire, pr)
			if !slices.Contains(lit, repo) {
				lit = append(lit, repo)
			}
		}
	}
	return fire, lit, nil
}

// handleDismiss puts a question aside ("Put aside").
func (w *Web) handleDismiss(rw http.ResponseWriter, r *http.Request, v *viewer) {
	id := r.PathValue("id")
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/me/inbox/"+url.PathEscape(id)+"/dismiss", nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	target := addQuery(safeReturn(r.PostFormValue("return"), "/"), "aside", id)
	if thread := r.PostFormValue("thread"); thread != "" {
		target = addQuery(target, "thread", thread)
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
