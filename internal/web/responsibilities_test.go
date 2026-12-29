package web_test

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

const (
	// carolDev reads acme/** by her group and secret/** by name.
	carolDev = "dev:carol:acme-devs"
)

func (a *app) declare(token, sessionID string, kind api.ResponsibilityKind, scopes ...string) {
	a.t.Helper()
	req := api.DeclareRequest{Kind: kind}
	for _, text := range scopes {
		sc, err := api.ParseScope(text, "")
		if err != nil {
			a.t.Fatal(err)
		}
		req.Scopes = append(req.Scopes, sc)
	}
	if s := a.apiAs(token, "POST", "/api/v1/sessions/"+sessionID+"/responsibilities", req, nil); s != http.StatusOK {
		a.t.Fatalf("declare %v: %d", scopes, s)
	}
}

// pin posts a note about a scope, which pins it.
func (a *app) pin(token, sessionID, scope, body string) api.Message {
	a.t.Helper()
	sc, err := api.ParseScope(scope, "")
	if err != nil {
		a.t.Fatal(err)
	}
	return a.postAs(token, api.PostMessageRequest{SessionID: sessionID, Kind: api.KindNote, Body: body, Scope: &sc})
}

// postedElsewhere stores a message about a scope in the room of a repository
// the scope does not name, as helpers before 0.18.0 could post.
func (a *app) postedElsewhere(repo string, kind api.MessageKind, scope, body string) {
	a.t.Helper()
	ctx := a.t.Context()
	sc, err := api.ParseScope(scope, "")
	if err != nil {
		a.t.Fatal(err)
	}
	room, err := a.st.EnsureRoom(ctx, api.RoomRepo, repo, "")
	if err == nil {
		_, _, err = a.st.PostMessage(ctx, store.NewMessage{RoomID: room.ID, Author: api.Principal{Person: "carol"},
			Kind: kind, Body: body, Scope: &sc, Pin: kind != api.KindQuestion, ExpiresAt: time.Now().Add(time.Hour)},
			func(store.Room, []store.Session, store.Message) []api.Delivery { return nil })
	}
	if err != nil {
		a.t.Fatal(err)
	}
}

// board returns the responsibilities page's main part, without the header.
func board(t *testing.T, b *browser, query string) string {
	t.Helper()
	status, body, _ := b.get("/responsibilities" + query)
	if status != http.StatusOK {
		t.Fatalf("GET /responsibilities%s: %d: %s", query, status, body)
	}
	_, main, _ := strings.Cut(body, "<main")
	return main
}

var holderPattern = regexp.MustCompile(`data-session="([^"]+)"`)

// holders are the sessions of the rows, in their order.
func holders(body string) []string {
	var out []string
	for _, m := range holderPattern.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

func lacks(t *testing.T, what, body string, unwanted ...string) {
	t.Helper()
	for _, s := range unwanted {
		if strings.Contains(body, s) {
			t.Errorf("%s names %q: %s", what, s, body)
		}
	}
}

func has(t *testing.T, what, body string, wanted ...string) {
	t.Helper()
	for _, s := range wanted {
		if !strings.Contains(body, s) {
			t.Errorf("%s lacks %q: %s", what, s, body)
		}
	}
}

// The list shows only what its reader may read, and nothing hidden leaves a
// trace: no row, count, filter option or pinned note.
func TestResponsibilitiesPageShowsOnlyReadable(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	secret, _ := a.inRepo(carolDev, "c1", "secret/plans")
	a.declare(aliceDev, mine.ID, api.Claims, "path:acme/api:ci/<b>x")
	a.declare(carolDev, secret.ID, api.WorkingOn, "path:secret/plans:launch", "branch:secret/plans:stealth", "alert:HiddenAlert")
	note := a.pin(aliceDev, mine.ID, "path:acme/api:ci/<b>x", "mind the <script>gap</script>")
	a.pin(carolDev, secret.ID, "path:secret/plans:launch", "classified pin")
	// a note on a scope bob may read, where he may not
	a.postedElsewhere("secret/plans", api.KindNote, "path:acme/api:ci/<b>x", "leaked pin")

	if secret.SessionHandle == "" {
		t.Fatal("no handle")
	}
	bob := a.login("bob", "acme-devs")
	// not the bare word "secret", which any session's random handle may hold
	hidden := []string{"secret/plans", secret.SessionHandle, "stealth", "launch", "HiddenAlert", "Carol", "carol", "classified", "leaked", secret.ID, "Older pinned"}
	body := board(t, bob, "")
	has(t, "list", body, "ci/&lt;b&gt;x", "claims", "declared", "while the session runs", `class="author">alice<`, `href="/sessions/`+mine.ID+`"`,
		"mind the", `href="/messages/`+note.ID+`"`, `<option value="acme/api">`, `<option value="alice">`)
	lacks(t, "list", body, append(hidden, "<script>gap", "<b>x")...)
	// the claim and the repository the session stands in
	if got := holders(body); !slices.Equal(got, []string{mine.ID, mine.ID}) {
		t.Errorf("rows of %v", got)
	}

	// filters and the search box give nothing away either
	for _, q := range []url.Values{
		{"repo": {"secret/plans"}},
		{"person": {"carol"}},
		{"session": {secret.ID}},
		{"scope_kind": {"alert"}},
		{"scope": {"alert:HiddenAlert"}},
		{"scope": {"repo:secret/plans"}},
		{"scope": {"launch"}, "repo": {"secret/plans"}},
	} {
		body := board(t, bob, "?"+q.Encode())
		if got := holders(body); len(got) != 0 {
			t.Errorf("%v: rows of %v", q, got)
		}
		// what the query says is echoed into the form
		lacks(t, q.Encode(), body, "Carol", "classified", "leaked", "stealth", "working on</td>")
	}
	body = board(t, bob, "?kind=working_on")
	if got := holders(body); !slices.Equal(got, []string{mine.ID}) {
		t.Errorf("working_on rows of %v", got)
	}
	lacks(t, "working_on", body, "Carol", "classified", "leaked", "stealth", secret.ID)
	body = board(t, bob, "?"+url.Values{"scope": {"path:acme/api:ci"}}.Encode())
	has(t, "search", body, "mind the", `class="author">alice<`)
	lacks(t, "search", body, "leaked", "classified", "Carol", secret.ID)

	// carol sees all of hers
	body = board(t, a.login("carol", "acme-devs"), "")
	has(t, "carol's list", body, "launch", "stealth", "HiddenAlert", "classified pin", "leaked pin", `<option value="secret/plans">`, `<option value="carol">`)
}

// Filters are GET parameters, and the list offers them.
func TestResponsibilitiesFilters(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	his, _ := a.inRepo(bobDev, "b1", "acme/web")
	a.declare(aliceDev, mine.ID, api.Claims, "path:acme/api:ci")
	a.declare(bobDev, his.ID, api.Reviewing, "mr:acme/web:7")
	a.declare(bobDev, his.ID, api.WaitingOn, "ticket:ABC-2")
	a.declare(bobDev, his.ID, api.WorkingOn, "repo:acme/web")
	b := a.login("alice", "acme-devs")
	for query, want := range map[string][]string{
		// besides the declared, each session stands in its repository
		"":                               {"ABC-2", "ci", "7", "acme/web", "acme/web", "acme/api"},
		"repo=acme/web":                  {"7", "acme/web", "acme/web"},
		"scope_kind=merge_request":       {"7"},
		"scope_kind=repo":                {"acme/web", "acme/web", "acme/api"},
		"kind=waiting_on":                {"ABC-2"},
		"claims=1":                       {"ci"},
		"claims=1&kind=reviewing":        {"ci"},
		"person=bob":                     {"ABC-2", "7", "acme/web", "acme/web"},
		"person=bob&scope_kind=ticket":   {"ABC-2"},
		"session=" + mine.ID:             {"ci", "acme/api"},
		"person=nobody":                  nil,
		"session=not-a-session&claims=1": nil,
	} {
		body := board(t, b, "?"+query)
		var got []string
		for _, m := range regexp.MustCompile(`data-scope="([^"]*)"`).FindAllStringSubmatch(body, -1) {
			key := m[1][strings.LastIndex(m[1], ":")+1:]
			got = append(got, key)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("?%s: scopes %v, want %v", query, got, want)
		}
		if len(want) == 0 {
			has(t, query, body, "No responsibilities match.")
		}
	}
	has(t, "filtered", board(t, b, "?repo=acme/web&scope_kind=repo&person=bob&kind=working_on"),
		`<option value="acme/web" selected>`, `<option value="repo" selected>`, `<option value="bob" selected>`, `<option value="working_on" selected>`)
}

// The search box answers like barcamp_who: the same rows in the same order.
func TestResponsibilitiesSearch(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	his, _ := a.inRepo(bobDev, "b1", "acme/api")
	third, _ := a.inRepo(carolDev, "c1", "acme/api")
	a.declare(bobDev, his.ID, api.WorkingOn, "path:acme/api:ci/pipeline/a.yml")
	a.declare(carolDev, third.ID, api.Reviewing, "repo:acme/api")
	a.declare(aliceDev, mine.ID, api.Claims, "path:acme/api:ci")
	a.pin(aliceDev, mine.ID, "path:acme/api:ci", "pinned on the parent")
	b := a.login("alice", "acme-devs")
	// for the whole repository also the three that stand in it
	for _, c := range []struct {
		scope, repo string
		rows        int
	}{
		{"path:acme/api:ci/pipeline", "", 3},
		{"ci/pipeline", "acme/api", 3},
		{"repo:acme/api", "", 6},
		{"repo:", "acme/api", 6},
	} {
		sc, err := api.ParseScope(c.scope, c.repo)
		if err != nil {
			t.Fatal(err)
		}
		var want api.ScopeLookup
		q := url.Values{"kind": {string(sc.Kind)}, "repo": {sc.Repo}, "key": {sc.Key}}
		if s := a.apiAs(aliceDev, "GET", "/api/v1/responsibilities?"+q.Encode(), nil, &want); s != http.StatusOK {
			t.Fatalf("lookup: %d", s)
		}
		var ids []string
		for _, r := range want.Responsibilities {
			ids = append(ids, r.Holder.SessionID)
		}
		body := board(t, b, "?"+url.Values{"scope": {c.scope}, "repo": {c.repo}}.Encode())
		if got := holders(body); len(ids) != c.rows || !slices.Equal(got, ids) {
			t.Errorf("%v: rows %v, barcamp_who %v", c, got, ids)
		}
		has(t, c.scope, body, "pinned on the parent")
	}
	has(t, "nobody", board(t, b, "?scope=ticket:ABC-9"), "Nobody is responsible for")

	for _, bad := range []string{"nope:<i>x", "ci/pipeline", "ticket:", "mr:acme/api:x"} {
		status, body, _ := b.get("/responsibilities?" + url.Values{"scope": {bad}}.Encode())
		if status != http.StatusBadRequest || !strings.Contains(body, `class="notice warn"`) || !strings.Contains(body, "scope") ||
			strings.Contains(body, "<i>x") || len(holders(body)) != 0 {
			t.Errorf("%q: %d %s", bad, status, body)
		}
	}
}

// A long list comes in pages, and what the reader may not see takes no room
// on them.
func TestResponsibilitiesPaging(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	secret, _ := a.inRepo(carolDev, "c1", "secret/plans")
	declare := func(token, session, repo string, n int) {
		var scopes []string
		for i := range n {
			scopes = append(scopes, fmt.Sprintf("path:%s:f%03d", repo, i))
			if len(scopes) == api.MaxScopes || i == n-1 {
				a.declare(token, session, api.Claims, scopes...)
				scopes = nil
			}
		}
	}
	declare(aliceDev, mine.ID, "acme/api", 105)
	declare(carolDev, secret.ID, "secret/plans", 120)
	b := a.login("bob", "acme-devs")
	first := board(t, b, "")
	if n := len(holders(first)); n != 100 {
		t.Fatalf("first page has %d rows", n)
	}
	has(t, "first page", first, `href="/responsibilities?offset=100">More responsibilities</a>`)
	second := board(t, b, "?offset=100")
	// 105 declared and the repository the session stands in
	if n := len(holders(second)); n != 6 {
		t.Fatalf("second page has %d rows", n)
	}
	has(t, "second page", second, "f104", `<a href="/responsibilities">First responsibilities</a>`)
	lacks(t, "second page", second, "More responsibilities")
}

// The session page leads to the session's responsibilities.
func TestSessionPageLinksResponsibilities(t *testing.T) {
	a := newApp(t, options{})
	// without a repository a session holds nothing from the start
	var res api.RegisterSessionResponse
	if s := a.apiAs(aliceDev, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessClaudeCode,
		HarnessSessionID: "a1", Attributes: []api.Attribute{}}, &res); s != http.StatusOK {
		t.Fatalf("register: %d", s)
	}
	mine := res.Session
	b := a.login("alice", "acme-devs")
	link := `href="/responsibilities?session=` + mine.ID + `"`
	_, body, _ := b.get("/sessions/" + mine.ID)
	lacks(t, "session page without responsibilities", body, link)
	a.declare(aliceDev, mine.ID, api.Claims, "path:acme/api:ci")
	_, body, _ = b.get("/sessions/" + mine.ID)
	has(t, "session page", body, link)
	has(t, "header", body, `<a href="/responsibilities">Responsibilities</a>`)
}

// A ticket's responsibility can be readable while its session is not: the
// row then neither links to the session nor says what it is doing. A pin
// whose message is deleted goes.
func TestResponsibilitiesOfAnUnreadableSession(t *testing.T) {
	a := newApp(t, options{})
	secret, _ := a.inRepo(carolDev, "c1", "secret/plans")
	a.declare(carolDev, secret.ID, api.WaitingOn, "ticket:SEC-1")
	b := a.login("bob", "acme-devs")
	lacks(t, "list", board(t, b, ""), "SEC-1")
	lacks(t, "search", board(t, b, "?scope=ticket:SEC-1"), secret.ID)

	// bob's repository takes up the ticket, which opens it to him
	his, _ := a.inRepo(bobDev, "b1", "acme/api")
	a.postAs(bobDev, api.PostMessageRequest{SessionID: his.ID, Kind: api.KindNote, Body: "taking it up",
		Scope: &api.Scope{Kind: api.ScopeTicket, Key: "SEC-1"}})
	for _, q := range []string{"", "?scope=ticket:SEC-1"} {
		body := board(t, b, q)
		has(t, "row"+q, body, "SEC-1", "waiting on", `data-session="`+secret.ID+`"`, "not shown")
		lacks(t, "row"+q, body, "/sessions/"+secret.ID)
		for row := range strings.SplitSeq(body, "</tr>") {
			if strings.Contains(row, `data-session="`+secret.ID+`"`) {
				lacks(t, "the row"+q, row, "dot-idle")
			}
		}
	}

	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	a.declare(aliceDev, mine.ID, api.Claims, "path:acme/api:ci")
	note := a.pin(aliceDev, mine.ID, "path:acme/api:ci", "short-lived pin")
	a.postedElsewhere("secret/plans", api.KindNote, "ticket:SEC-1", "secret repo pin")
	has(t, "pinned", board(t, b, ""), "short-lived pin")
	lacks(t, "pinned", board(t, b, ""), "secret repo pin")
	if s := a.apiAs(aliceDev, "DELETE", "/api/v1/messages/"+note.ID, nil, nil); s != http.StatusNoContent {
		t.Fatalf("delete: %d", s)
	}
	lacks(t, "after deleting", board(t, b, ""), "short-lived pin")
}

// A scope's page keeps its history: its messages in pages, each leading to
// its thread and none twice beside the pins, and who held it before. Nothing
// its reader may not read leaves a trace.
func TestScopeHistoryPage(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.inRepo(aliceDev, "a1", "acme/api")
	secret, _ := a.inRepo(carolDev, "c1", "secret/plans")
	post := func(token, session, scope string, kind api.MessageKind, subject, body string) api.Message {
		t.Helper()
		sc, err := api.ParseScope(scope, "")
		if err != nil {
			t.Fatal(err)
		}
		return a.postAs(token, api.PostMessageRequest{SessionID: session, Kind: kind, Scope: &sc,
			Subject: subject, Body: body})
	}
	first := post(aliceDev, mine.ID, "path:acme/api:ci/a.yml", api.KindQuestion, "", "oldest <b>question</b> here")
	a.postedElsewhere("secret/plans", api.KindQuestion, "path:acme/api:ci", "leaked question")
	pinned := a.pin(aliceDev, mine.ID, "path:acme/api:ci", "pinned note")
	post(aliceDev, mine.ID, "path:acme/api:ci/a.yml", api.KindQuestion, "About the runner", "body under a subject")

	his, _ := a.inRepo(bobDev, "b1", "acme/api")
	var held api.DeclareResponse
	sc := api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: "ci"}
	a.apiAs(bobDev, "POST", "/api/v1/sessions/"+his.ID+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{sc}}, &held)
	if s := a.apiAs(bobDev, "DELETE", "/api/v1/sessions/"+his.ID+"/responsibilities/"+held.Responsibilities[0].ID, nil, nil); s != http.StatusNoContent {
		t.Fatalf("release: %d", s)
	}

	b := a.login("alice", "acme-devs")
	body := board(t, b, "?scope=path:acme/api:ci")
	_, past, ok := strings.Cut(body, `id="past-h"`)
	past, _, _ = strings.Cut(past, "</section>")
	if !ok {
		t.Fatalf("no past holders: %s", body)
	}
	has(t, "held before", past, "bob", `href="/sessions/`+his.ID+`"`, "claims", "<code>ci</code>")
	_, msgs, ok := strings.Cut(body, `id="messages-h"`)
	if !ok {
		t.Fatalf("no messages: %s", body)
	}
	has(t, "messages", msgs, "About the runner", "oldest", "question", `class="kind">Ask<`, "alice", `<code>ci/a.yml</code></a>`,
		`href="/messages/`+first.ID+`"`)
	lacks(t, "messages", msgs, "pinned note", "body under a subject", "Older messages")
	if strings.Index(msgs, "About the runner") > strings.Index(msgs, "oldest") {
		t.Errorf("not newest first: %s", msgs)
	}
	if n := strings.Count(body, `href="/messages/`+pinned.ID+`"`); n != 1 {
		t.Errorf("the pinned message is listed %d times", n)
	}
	lacks(t, "the page", body, "leaked", "<b>question", secret.ID)

	// pages
	for i := range 3 {
		s, _ := a.inRepo(aliceDev, fmt.Sprintf("p%d", i), "acme/api")
		for j := range 17 {
			post(aliceDev, s.ID, "repo:acme/api", api.KindQuestion, "", fmt.Sprintf("filler %d-%d", i, j))
		}
	}
	body = board(t, b, "?scope=repo:acme/api")
	next := regexp.MustCompile(`href="([^"]*before=[^"]*)">Older messages</a>`).FindStringSubmatch(body)
	if next == nil {
		t.Fatalf("no next page: %s", body)
	}
	lacks(t, "first page", body, "oldest")
	older := board(t, b, strings.TrimPrefix(html.UnescapeString(next[1]), "/responsibilities"))
	has(t, "second page", older, "oldest", "Newest messages</a>")
	lacks(t, "second page", older, "Older messages</a>", "leaked")

	// none for an alert, which no provider knows
	a.pin(aliceDev, mine.ID, "alert:DiskFull", "about the disk")
	lacks(t, "alert", board(t, b, "?scope=alert:DiskFull"), `id="messages-h"`, `id="past-h"`)
}
