package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// purged is the outcome of a purge, carried in the query of the page a
// purge redirects to.
type purged struct {
	Shown                      bool
	Messages, Turns, Summaries int64
}

func (p purged) query() string {
	return url.Values{
		"messages":  {strconv.FormatInt(p.Messages, 10)},
		"turns":     {strconv.FormatInt(p.Turns, 10)},
		"summaries": {strconv.FormatInt(p.Summaries, 10)},
	}.Encode()
}

func purgedFrom(q url.Values) purged {
	var p purged
	var err error
	if p.Messages, err = strconv.ParseInt(q.Get("messages"), 10, 64); err != nil {
		return purged{}
	}
	p.Turns, _ = strconv.ParseInt(q.Get("turns"), 10, 64)
	p.Summaries, _ = strconv.ParseInt(q.Get("summaries"), 10, 64)
	p.Shown = true
	return p
}

// segment is a piece of a search snippet; Mark is set for matched text.
type segment struct {
	Text string
	Mark bool
}

// marks splits a snippet whose matches the server wrapped in ** into
// segments, so templates can highlight them while still escaping the text.
// The text reads as plain text: Markdown's code ticks and link targets go,
// and the labels a transcript chunk puts before its parts become breaks.
func marks(snippet string) []segment {
	_, snippet = snippetRole(snippet)
	parts := strings.Split(snippetText(snippet), "**")
	out := make([]segment, 0, len(parts))
	for i, p := range parts {
		if p != "" {
			out = append(out, segment{Text: p, Mark: i%2 == 1})
		}
	}
	return out
}

// chunkRoles are the labels search puts before the parts of a transcript
// chunk, and what the page calls them.
var chunkRoles = []struct{ prefix, label string }{
	{"user: ", "Prompt"}, {"assistant: ", "Reply"}, {"thinking: ", "Thinking"},
	{"system: ", "System"}, {"tool output: ", "Tool output"},
}

// snippetRole splits the label of the part a snippet starts with from it.
func snippetRole(s string) (label, rest string) {
	for _, r := range chunkRoles {
		if strings.HasPrefix(s, r.prefix) {
			return r.label, s[len(r.prefix):]
		}
	}
	return "", s
}

// markdownLink matches a Markdown link, keeping its text.
var markdownLink = regexp.MustCompile(`!?\[([^\]]*)\]\([^)\s]*\)`)

// snippetText turns a piece of snippet into plain text.
func snippetText(s string) string {
	s = markdownLink.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "")
	for _, r := range chunkRoles {
		s = strings.ReplaceAll(s, "\n"+r.prefix, "\n")
	}
	return s
}

type sessionPage struct {
	Session api.Session
	// Transcript is false when the viewer may see the session but not
	// its turns and summary.
	Transcript bool
	// Index outlines every turn; the page renders the turns of one page.
	Index   []indexEntry
	Page    turnPage
	Summary *api.Summary
	Pin     *api.Pin
	// Owner may release held turns; Manage (owner or administrator) may
	// delete, pin and purge.
	Owner  bool
	Manage bool
	// Totals adds up the turns' outlines.
	Totals transcript.Outline
	// KeptDays is how long the transcript is kept, 0 when unknown.
	KeptDays int
	// Open opens the transcript, for a link to one of its turns.
	Open bool
	// Head and Rest split the timeline where it folds.
	Head, Rest []indexEntry
	// Done says what the last action on a turn did.
	Done string
	// Q is the search that led here, for the page to mark its words.
	Q string
}

// timelineCtx is what the timeline partial needs.
type timelineCtx struct {
	Session string
	Entries []indexEntry
}

// timelineFold is how many prompts the timeline lists before it folds the
// rest away.
const timelineFold = 20

// indexEntry is a turn in the session's timeline; Held is set while the
// server's scan holds it for review. Day starts a new day of the timeline.
type indexEntry struct {
	transcript.Outline
	Held, Day bool
}

// heldTurn is a turn of the API with where the server's scan found what
// holds it, when the server tells.
type heldTurn struct {
	api.Turn
	Findings []finding `json:"findings,omitempty"`
}

// secretMark is a finding located in its turn: Text is what the page marks
// for the owner, who alone sees a held turn; empty when the finding does
// not point into the turn's text.
type secretMark struct {
	finding
	Text string
}

// locate finds the text a finding points at: bytes Start to End of the
// content of the entry EntryKey.
func locate(t api.Turn, f finding) string {
	for _, e := range t.Entries {
		if e.Key == f.EntryKey && f.Start >= 0 && f.Start < f.End && f.End <= len(e.Content) {
			return e.Content[f.Start:f.End]
		}
	}
	return ""
}

// pageTarget is the turn a session page link names: ?turn=, or the turn
// running at ?at=; 0 for none.
func pageTarget(q url.Values, turns []api.Turn) int64 {
	if seq, err := strconv.ParseInt(q.Get("turn"), 10, 64); err == nil {
		return seq
	}
	if at, err := time.Parse(time.RFC3339Nano, q.Get("at")); err == nil {
		for _, t := range turns {
			if t.Covers(at) {
				return t.TurnSeq
			}
		}
	}
	return 0
}

// optional runs an API call whose 403 and 404 mean "nothing to show".
func optional(err error) (bool, error) {
	if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden {
		return false, nil
	}
	return err == nil, err
}

func (w *Web) handleSession(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	ctx := r.Context()
	base := "/api/v1/sessions/" + url.PathEscape(r.PathValue("id"))
	var p sessionPage
	if err := c.do(ctx, "GET", base, nil, nil, &p.Session); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Owner = v.ID.Owns(p.Session.Owner.Person)
	p.Manage = p.Owner || v.Admin
	var held []heldTurn
	var err error
	if p.Transcript, err = optional(c.do(ctx, "GET", base+"/turns", nil, nil, &held)); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	turns := make([]api.Turn, len(held))
	marks := map[int64][]secretMark{}
	lastDay := ""
	for i, h := range held {
		turns[i] = h.Turn
		for _, f := range h.Findings {
			marks[h.TurnSeq] = append(marks[h.TurnSeq], secretMark{finding: f, Text: locate(h.Turn, f)})
		}
	}
	for _, t := range turns {
		o := transcript.OutlineOf(t)
		day := utcDay(o.Start)
		e := indexEntry{Outline: o, Held: t.Quarantined, Day: day != lastDay}
		lastDay = day
		p.Index = append(p.Index, e)
		p.Totals.ToolCalls += o.ToolCalls
		p.Totals.EditedFiles += o.EditedFiles
		p.Totals.MessagesPosted += o.MessagesPosted
		p.Totals.Subagents += o.Subagents
	}
	p.Head, p.Rest = p.Index, nil
	if len(p.Index) > timelineFold {
		p.Head, p.Rest = p.Index[:timelineFold], p.Index[timelineFold:]
	}
	if len(turns) > 0 {
		p.KeptDays = int(math.Round(turns[0].ExpiresAt.Sub(turns[0].CreatedAt).Hours() / 24))
	}
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	target := pageTarget(q, turns)
	p.Page = pageOf(turns, target, page)
	for i := range p.Page.Turns {
		p.Page.Turns[i].Marks = marks[p.Page.Turns[i].TurnSeq]
	}
	p.Open = target != 0 || q.Get("page") != "" || q.Get("q") != ""
	p.Q = q.Get("q")
	switch q.Get("done") {
	case "released":
		p.Done = "Released. Readers of the repository see this part now, and search finds it."
	case "deleted":
		p.Done = "Deleted. The part is gone for everyone."
	}
	if p.Transcript {
		var s api.Summary
		ok, err := optional(c.do(ctx, "GET", base+"/summary", nil, nil, &s))
		if err != nil {
			w.fail(rw, r, v, err)
			return
		}
		if ok {
			p.Summary = &s
		}
	}
	var pin api.Pin
	ok, err := optional(c.do(ctx, "GET", base+"/pin", nil, nil, &pin))
	if err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if ok {
		p.Pin = &pin
	}
	w.render(rw, r, http.StatusOK, "session", p.Session.SessionName, "sessions", v, p)
}

// sessionAction runs one API call on a session's memory and goes back to
// the session page.
func (w *Web) sessionAction(method, suffix string, body func(*http.Request) (any, bool)) pageHandler {
	return func(rw http.ResponseWriter, r *http.Request, v *viewer) {
		id := url.PathEscape(r.PathValue("id"))
		path := "/api/v1/sessions/" + id + suffix
		if seq := r.PathValue("seq"); seq != "" {
			path = strings.Replace(path, "{seq}", url.PathEscape(seq), 1)
		}
		var b any
		if body != nil {
			var ok bool
			if b, ok = body(r); !ok {
				w.message(rw, r, v, http.StatusBadRequest, "Not possible", "Check the form and try again.")
				return
			}
		}
		if err := w.api(v).do(r.Context(), method, path, nil, b, nil); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		target := "/sessions/" + id
		if seq := r.PathValue("seq"); seq != "" {
			// a released turn stays in place; a deleted one is gone
			if method == "DELETE" {
				target += "?done=deleted#transcript"
			} else {
				target += "?turn=" + url.QueryEscape(seq) + "&done=released#turn-" + url.PathEscape(seq)
			}
		}
		http.Redirect(rw, r, target, http.StatusSeeOther)
	}
}

// pinBody reads the pin form: a reason and an optional last day (UTC).
func pinBody(r *http.Request) (any, bool) {
	req := api.PinRequest{Reason: strings.TrimSpace(r.PostFormValue("reason"))}
	if u := r.PostFormValue("until"); u != "" {
		d, err := time.Parse("2006-01-02", u)
		if err != nil {
			return nil, false
		}
		d = d.Add(24*time.Hour - time.Second)
		req.Until = &d
	}
	return req, req.Reason != ""
}

// handlePurgeSession deletes a session's memory and the messages it wrote,
// as its owner or as an administrator.
func (w *Web) handlePurgeSession(rw http.ResponseWriter, r *http.Request, v *viewer) {
	path := "/api/v1/me/purge"
	if v.Admin {
		path = "/api/v1/admin/purge"
	}
	var res api.PurgeResponse
	if err := w.api(v).do(r.Context(), "POST", path, nil, api.PurgeRequest{SessionID: r.PathValue("id")}, &res); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/me?"+purged{Messages: res.Messages, Turns: res.Turns, Summaries: res.Summaries}.query(), http.StatusSeeOther)
}

type searchPage struct {
	// Attribute filters by one attribute of the writing session, name=value.
	Q, Repo, Attribute, Person, Harness, Since, Until string
	// Room keeps the search to one room, named RoomName.
	Room, RoomName string
	Searched       bool
	Hits           []searchHit
	// Filtered is set when a filter other than the room is set.
	Filtered bool
	// Error says in words why the search could not run.
	Error string
	// More links to the next results, First to the first ones when this
	// page shows later results, from hit From.
	More, First string
	From        int
}

// searchLimit is how many results a search page shows.
const searchLimit = 50

// searchHit is a search result with the label of the part it matched.
type searchHit struct {
	api.SearchHit
	// Match says how the hit matched the query: "phrase", "all" or "some".
	Match string `json:"match,omitempty"`
	Role  string `json:"-"`
}

// MatchLabel says in words how the hit matched; servers before the match
// field only flag hits that match some words.
func (h searchHit) MatchLabel() string {
	switch {
	case h.Match == "phrase":
		return "matches the phrase"
	case h.Match == "all":
		return "matches every word"
	case h.Match == "some" || h.Partial:
		return "matches some words"
	}
	return ""
}

// searchResults is a page of search hits; NextOffset is set when more
// follow. Servers before paging answer a plain list.
type searchResults struct {
	Hits       []searchHit `json:"hits"`
	NextOffset int         `json:"next_offset,omitempty"`
}

func (s *searchResults) UnmarshalJSON(b []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("[")) {
		return json.Unmarshal(b, &s.Hits)
	}
	type plain searchResults
	return json.Unmarshal(b, (*plain)(s))
}

// RoomLink opens a message hit in its room, beside the conversation in its
// thread; the room page moves a reply to its thread.
func (h searchHit) RoomLink() string {
	return threadLink(h.RoomID, h.ID) + "#t-" + url.PathEscape(h.ID)
}

// searchErrors put the API's refusals of a query in words.
var searchErrors = map[string]string{
	"q must be non-empty and at most 500 characters":           "Search for at most 500 characters.",
	"q needs at least one word or phrase that is not excluded": "Add a word or phrase to look for: a search of only excluded -words finds nothing.",
	"room must be a room id":                                   "The room to search in does not exist.",
}

func (w *Web) handleSearch(rw http.ResponseWriter, r *http.Request, v *viewer) {
	q := r.URL.Query()
	p := searchPage{Q: q.Get("q"), Repo: q.Get("repo"), Attribute: q.Get("attribute"), Person: q.Get("person"),
		Harness: q.Get("harness"), Since: q.Get("since"), Until: q.Get("until"), Room: q.Get("room")}
	p.Filtered = p.Repo != "" || p.Attribute != "" || p.Person != "" || p.Harness != "" || p.Since != "" || p.Until != ""
	if p.Room != "" {
		var room api.Room
		if err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(p.Room), nil, nil, &room); err != nil {
			w.fail(rw, r, v, err)
			return
		}
		p.RoomName = roomTitle(room)
	}
	box := searchBox{Q: p.Q, Room: p.Room, RoomName: p.RoomName}
	if strings.TrimSpace(p.Q) == "" {
		w.renderPage(rw, r, http.StatusOK, "search", page{Title: "Search", Nav: "search", V: v, Search: box, Data: p})
		return
	}
	aq := url.Values{"q": {p.Q}, "limit": {strconv.Itoa(searchLimit)}, "format": {"page"}}
	if offset, err := strconv.Atoi(q.Get("offset")); err == nil && offset > 0 {
		aq.Set("offset", strconv.Itoa(offset))
		p.From = offset + 1
		first := r.URL.Query()
		first.Del("offset")
		p.First = "/search?" + first.Encode()
	}
	setNonEmpty(aq, "repo", p.Repo, "attribute", p.Attribute, "person", p.Person, "harness", p.Harness, "room", p.Room)
	// Date inputs give days; until includes its whole day.
	for k, val := range map[string]string{"since": p.Since, "until": p.Until} {
		if val == "" {
			continue
		}
		d, err := time.Parse("2006-01-02", val)
		if err != nil {
			p.Error = "Dates must look like 2026-12-31."
			w.renderPage(rw, r, http.StatusBadRequest, "search", page{Title: "Search", Nav: "search", V: v, Search: box, Data: p})
			return
		}
		if k == "until" {
			d = d.Add(24 * time.Hour)
		}
		aq.Set(k, d.Format(time.RFC3339))
	}
	var res searchResults
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/search", aq, nil, &res); err != nil {
		var ae *apiError
		if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest {
			w.fail(rw, r, v, err)
			return
		}
		// A refused query stays in the field, with what to change.
		p.Error = searchErrors[ae.Body.Message]
		if p.Error == "" {
			p.Error = "This search cannot run: " + ae.Body.Message + "."
		}
		w.renderPage(rw, r, http.StatusBadRequest, "search", page{Title: "Search", Nav: "search", V: v, Search: box, Data: p})
		return
	}
	p.Searched = true
	p.Hits = res.Hits
	for i := range p.Hits {
		p.Hits[i].Role, _ = snippetRole(p.Hits[i].Snippet)
	}
	if res.NextOffset > 0 {
		more := r.URL.Query()
		more.Set("offset", strconv.Itoa(res.NextOffset))
		p.More = "/search?" + more.Encode()
	}
	w.renderPage(rw, r, http.StatusOK, "search", page{Title: "Search", Nav: "search", V: v, Search: box, Data: p})
}

type mePage struct {
	Workstations []api.Workstation
	Sessions     []api.Session
	Messages     []messageView
	Older        string
	AccessLog    []api.AccessLogEntry
	OlderReads   string
	Purged       purged
	Revoked      bool
	Return       string
	Privacy      privacy
}

func (w *Web) handleMe(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	ctx := r.Context()
	q := r.URL.Query()
	p := mePage{Revoked: q.Get("revoked") != "", Purged: purgedFrom(q), Return: r.URL.RequestURI()}
	var err error
	if p.Privacy, err = w.privacyOf(ctx, v); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Privacy.Saved = q.Get("saved") == "privacy"
	if err := c.do(ctx, "GET", "/api/v1/workstations", nil, nil, &p.Workstations); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if err := c.do(ctx, "GET", "/api/v1/sessions", url.Values{"person": {v.ID.Person}, "limit": {"20"}}, nil, &p.Sessions); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	mq := url.Values{"limit": {strconv.Itoa(historyPage)}}
	setNonEmpty(mq, "before", q.Get("before"))
	var msgs []api.Message
	if err := c.do(ctx, "GET", "/api/v1/me/messages", mq, nil, &msgs); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Messages = v.messages(msgs)
	if len(msgs) == historyPage {
		p.Older = strconv.FormatInt(msgs[len(msgs)-1].Seq, 10)
	}
	lq := url.Values{"limit": {strconv.Itoa(historyPage)}}
	setNonEmpty(lq, "before", q.Get("reads_before"))
	if err := c.do(ctx, "GET", "/api/v1/me/access-log", lq, nil, &p.AccessLog); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if len(p.AccessLog) == historyPage {
		p.OlderReads = p.AccessLog[len(p.AccessLog)-1].At.Format(time.RFC3339Nano)
	}
	w.render(rw, r, http.StatusOK, "me", "Mine", "me", v, p)
}

// localTime is the layout of datetime-local inputs, read as UTC.
const localTime = "2006-01-02T15:04"

// rangeOf reads the since and until fields of a purge form; empty fields
// leave that bound open.
func rangeOf(r *http.Request) (since, until *time.Time, ok bool) {
	parse := func(name string) (*time.Time, bool) {
		v := r.PostFormValue(name)
		if v == "" {
			return nil, true
		}
		t, err := time.Parse(localTime, v)
		return &t, err == nil
	}
	since, ok1 := parse("since")
	until, ok2 := parse("until")
	return since, until, ok1 && ok2
}

// handleMyPurge deletes everything the viewer wrote in a time range:
// messages, transcript turns and summaries.
func (w *Web) handleMyPurge(rw http.ResponseWriter, r *http.Request, v *viewer) {
	since, until, ok := rangeOf(r)
	if !ok || since == nil || until == nil {
		w.message(rw, r, v, http.StatusBadRequest, "Not possible", "Give both times of the range.")
		return
	}
	var res api.PurgeResponse
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/me/purge", nil, api.PurgeRequest{Since: since, Until: until}, &res); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/me?"+purged{Messages: res.Messages, Turns: res.Turns, Summaries: res.Summaries}.query(), http.StatusSeeOther)
}

type adminPage struct {
	Retention []Retention
	Purged    purged
}

func (w *Web) handleAdmin(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if !v.Admin {
		w.message(rw, r, v, http.StatusForbidden, "No access", "Only administrators see this page.")
		return
	}
	w.render(rw, r, http.StatusOK, "admin", "Admin", "admin", v, adminPage{Retention: w.cfg.Retention, Purged: purgedFrom(r.URL.Query())})
}

// handleAdminPurge deletes one session's memory and messages, or a
// person's items in a time range.
func (w *Web) handleAdminPurge(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if !v.Admin {
		w.message(rw, r, v, http.StatusForbidden, "No access", "Only administrators purge.")
		return
	}
	since, until, ok := rangeOf(r)
	req := api.PurgeRequest{
		SessionID: strings.TrimSpace(r.PostFormValue("session_id")), Person: strings.TrimSpace(r.PostFormValue("person")),
		Since: since, Until: until,
	}
	if !ok || (req.SessionID == "") == (req.Person == "") {
		w.message(rw, r, v, http.StatusBadRequest, "Not possible", "Give either a session or a person, and valid times.")
		return
	}
	var res api.PurgeResponse
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/admin/purge", nil, req, &res); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/admin?"+purged{Messages: res.Messages, Turns: res.Turns, Summaries: res.Summaries}.query(), http.StatusSeeOther)
}
