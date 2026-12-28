package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// scopeHelp says how a tool takes a scope (api.ParseScope).
const scopeHelp = "an existing file or directory of this session's repository (ci/pipeline/), !<number> for a merge request, or branch:<name>, " +
	"ticket:<key>, alert:<name>, incident:<id>; another repository as path:group/project:<path>, a whole one as repo:group/project"

var errNoResponsibilities = errors.New("the server is older and has no responsibilities: use a room and mentions")

// olderServer reports whether the server has no such route: its answer then
// is not an API error.
func olderServer(err error) bool {
	var le *agent.LocalError
	return errors.As(err, &le) && le.Status == http.StatusNotFound && le.Body.Code == ""
}

// scopeError says what an older server's refusal of a scope means.
func scopeError(err error) error {
	var le *agent.LocalError
	switch {
	case olderServer(err):
		return errNoResponsibilities
	case errors.As(err, &le) && strings.Contains(le.Body.Message, fmt.Sprintf("unknown scope kind %q", api.ScopeRepo)):
		return errors.New("the server is older and takes no whole-repository scopes: name a directory, branch or merge request, " +
			"or use a room and mentions")
	}
	return err
}

// ResponsibilityInput is barcamp_responsibility's input.
type ResponsibilityInput struct {
	Action string                 `json:"action" jsonschema:"declare, release or list"`
	Kind   api.ResponsibilityKind `json:"kind,omitempty" jsonschema:"claims (others ask before they change it; the default), working_on, reviewing or waiting_on; release takes every kind without it"`
	Scopes []string               `json:"scopes,omitempty" jsonschema:"what, for declare and release"`
	Until  string                 `json:"until,omitempty" jsonschema:"declare only, how long: session (while this session runs, the default), subject_ends (until the merge request merges or the ticket closes), a duration such as 2h or 3d, or an RFC 3339 time"`
	New    bool                   `json:"new,omitempty" jsonschema:"declare only: the paths that don't exist yet are files you are about to create"`
}

type scopeRow struct {
	Scope   string                 `json:"scope"`
	Kind    api.ResponsibilityKind `json:"kind"`
	Holder  string                 `json:"holder"`
	Session string                 `json:"session,omitempty"`
	Origin  api.Origin             `json:"origin"`
	// Activity is now or recent, State away or stopped; both empty
	// otherwise.
	Activity api.ScopeActivity `json:"activity,omitempty"`
	State    string            `json:"state,omitempty"`
	Until    string            `json:"until"`
}

// ResponsibilityOutput is barcamp_responsibility's structured result: other
// sessions' rows are untrusted peer content.
type ResponsibilityOutput struct {
	Responsibilities []scopeRow `json:"responsibilities"`
	// Overlaps are what other sessions hold on the declared scopes.
	Overlaps []scopeRow `json:"overlaps,omitempty"`
	ActedAs  string     `json:"acted_as,omitempty"`
}

// WhoInput is barcamp_who's input.
type WhoInput struct {
	Scope string `json:"scope" jsonschema:"what you want to know about"`
	New   bool   `json:"new,omitempty" jsonschema:"the path does not exist yet: it is a file you are about to create"`
}

// WhoOutput is barcamp_who's structured result: untrusted peer content.
type WhoOutput struct {
	Scope string `json:"scope"`
	// Responsibilities are ranked: claims, then those at it now, then in
	// the last hour, then the rest.
	Responsibilities []scopeRow `json:"responsibilities"`
	More             bool       `json:"more,omitempty"`
}

func untilText(r api.Responsibility) string {
	switch {
	case r.UntilSubjectEnds:
		return "until its subject ends"
	case r.WhileSession:
		return "while the session runs"
	}
	return "until " + r.ExpiresAt.UTC().Format(time.RFC3339)
}

func scopeRows(list []api.Responsibility, repo string) []scopeRow {
	rows := []scopeRow{}
	for _, r := range list {
		row := scopeRow{Scope: r.Scope.Ref(repo), Kind: r.Kind, Holder: authorName(r.Holder), Session: r.Holder.SessionID,
			Origin: r.Origin, Activity: r.Activity, Until: untilText(r)}
		switch {
		case r.Stopped:
			row.State = "stopped"
		case r.AwaySince != nil:
			row.State = "away"
		}
		rows = append(rows, row)
	}
	return rows
}

// term reads how long a declaration lasts.
func term(until string) (api.Term, error) {
	switch until {
	case "", "session":
		return api.Term{WhileSession: true}, nil
	case "subject_ends":
		return api.Term{UntilSubjectEnds: true}, nil
	}
	if at, err := time.Parse(time.RFC3339, until); err == nil {
		return api.Term{Until: &at}, nil
	}
	d, err := time.ParseDuration(until)
	if days, ok := strings.CutSuffix(until, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(min(n, 36500)) * 24 * time.Hour
	}
	if err != nil || d < time.Second {
		return api.Term{}, errors.New("until must be session, subject_ends, a duration such as 90m, 2h or 3d, or an RFC 3339 time")
	}
	return api.Term{DurationSeconds: int64(d / time.Second)}, nil
}

func parseScopes(texts []string, repo string) ([]api.Scope, error) {
	var out []api.Scope
	for _, t := range texts {
		sc, err := api.ParseScope(t, repo)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	if len(out) == 0 {
		return nil, errors.New("name at least one scope: " + scopeHelp)
	}
	return out, nil
}

func (s *server) responsibility(ctx context.Context, _ *mcp.CallToolRequest, in ResponsibilityInput) (*mcp.CallToolResult, ResponsibilityOutput, error) {
	var none ResponsibilityOutput
	me, err := s.self(ctx)
	if err != nil {
		return nil, none, err
	}
	path := "/v1/sessions/" + url.PathEscape(me.SessionID) + "/responsibilities"
	out := ResponsibilityOutput{Responsibilities: []scopeRow{}}
	switch in.Action {
	case "declare":
		scopes, err := parseScopes(in.Scopes, me.Repo)
		if err != nil {
			return nil, none, err
		}
		scopes, said, err := s.resolveScopes(ctx, me, scopes, in.New)
		if err != nil {
			return nil, none, err
		}
		t, err := term(in.Until)
		if err != nil {
			return nil, none, err
		}
		if in.Kind == "" {
			in.Kind = api.Claims
		}
		var resp api.DeclareResponse
		if err := s.o.Helper.Do(ctx, http.MethodPost, path, api.DeclareRequest{Kind: in.Kind, Scopes: scopes, Term: t}, &resp); err != nil {
			return nil, none, scopeError(err)
		}
		out.Responsibilities, out.Overlaps = scopeRows(resp.Responsibilities, me.Repo), scopeRows(resp.Overlaps, me.Repo)
		out.ActedAs = actedAs(me)
		var declared []string
		for _, r := range out.Responsibilities {
			declared = append(declared, fmt.Sprintf("%s %s %s", r.Kind, r.Scope, r.Until))
		}
		text := "Declared: " + strings.Join(declared, "; ") + "." + said + asNote(me)
		// what is pinned there; an older helper or server answers nothing
		var told api.HelperTouchResponse
		if err := s.o.Helper.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(me.HarnessSessionID)+"/touch",
			api.HelperTouchRequest{Scopes: scopes}, &told); err == nil && told.Text != "" {
			text += "\n" + told.Text + "\n"
		}
		if len(out.Overlaps) == 0 {
			return textResult(text), out, nil
		}
		return jsonResult(text+" Others hold these too (claims never block: agree with them before you change it).\n"+untrusted, out.Overlaps, out)
	case "release", "list":
		var list []api.Responsibility
		if err := s.o.Helper.Do(ctx, http.MethodGet, path, nil, &list); err != nil {
			return nil, none, scopeError(err)
		}
		if in.Action == "list" {
			out.Responsibilities = scopeRows(list, me.Repo)
			return jsonResult("What this session is responsible for.\n", out.Responsibilities, out)
		}
		scopes, err := parseScopes(in.Scopes, me.Repo)
		if err != nil {
			return nil, none, err
		}
		var released []string
		for _, r := range s.held(ctx, me, list, scopes) {
			if in.Kind != "" && r.Kind != in.Kind {
				continue
			}
			if err := s.o.Helper.Do(ctx, http.MethodDelete, path+"/"+url.PathEscape(r.ID), nil, nil); err != nil {
				return nil, none, err
			}
			out.Responsibilities = append(out.Responsibilities, scopeRows([]api.Responsibility{r}, me.Repo)...)
			released = append(released, string(r.Kind)+" "+r.Scope.Ref(me.Repo))
		}
		if len(released) == 0 {
			return textResult("This session holds none of these; action=list shows what it holds."), out, nil
		}
		out.ActedAs = actedAs(me)
		return textResult("Released " + strings.Join(released, ", ") + "." + asNote(me)), out, nil
	}
	return nil, none, errors.New("action must be declare, release or list")
}

func (s *server) who(ctx context.Context, _ *mcp.CallToolRequest, in WhoInput) (*mcp.CallToolResult, WhoOutput, error) {
	var none WhoOutput
	me, err := s.self(ctx)
	if err != nil {
		return nil, none, err
	}
	sc, err := api.ParseScope(in.Scope, me.Repo)
	if err != nil {
		return nil, none, err
	}
	checked, err := s.checkScopes(ctx, me, []api.Scope{sc}, in.New)
	if err != nil {
		return nil, none, err
	}
	resp, sc, said, err := s.lookupScope(ctx, me, checked[0], in.New)
	if err != nil {
		return nil, none, err
	}
	out := WhoOutput{Scope: sc.Ref(me.Repo), Responsibilities: scopeRows(resp.Responsibilities, me.Repo), More: resp.More}
	if len(out.Responsibilities) == 0 {
		return textResult("Nobody is responsible for " + out.Scope + "." + said), out, nil
	}
	return jsonResult("Who is responsible for "+out.Scope+", claims first."+said+"\n"+untrusted, out.Responsibilities, out)
}

// reachFacts says whom the scope of a posted message reached; the stopped
// sessions are stoppedFact's.
func reachFacts(sc api.Scope, repo string, kind api.MessageKind, reach *api.ScopeReach) []string {
	ref := sc.Ref(repo)
	who := func(list []api.ReachedSession) string {
		var out []string
		for _, r := range list {
			note := kindName(r.Kind)
			if r.AwaySince != nil {
				note += "; away, gets it when heard from again"
			}
			out = append(out, fmt.Sprintf("%s (%s)", authorName(r.Principal), note))
		}
		return strings.Join(out, ", ")
	}
	var facts []string
	if len(reach.Sessions) > 0 {
		how := "It wakes"
		if kind == api.KindWarning {
			how = "At their next turn boundary it reaches"
		}
		facts = append(facts, fmt.Sprintf("%s those responsible for %s: %s.", how, ref, who(reach.Sessions)))
	}
	switch {
	case !reach.NobodyResponsible:
	case sc.Kind == api.ScopeRepo && kind == api.KindQuestion:
		facts = append(facts, "Nobody is responsible for the whole repository "+ref+", so its scope woke nobody: ask about a "+
			"narrower scope (a directory, branch or merge request) or mention a session (barcamp_presence lists them).")
	default:
		facts = append(facts, "Nobody is responsible for "+ref+": nobody got it. Ask your user, or post to the room without scope.")
	}
	if reach.Pinned {
		facts = append(facts, "Pinned to "+ref+": a session that touches it is told once.")
	} else if kind == api.KindNote {
		facts = append(facts, "Not pinned: "+ref+" has ended already, so no session will be told.")
	}
	return facts
}

func kindName(k api.ResponsibilityKind) string { return strings.ReplaceAll(string(k), "_", " ") }

// stoppedFact names the sessions a post did not reach as they are stopped,
// and since when.
func stoppedFact(kind api.MessageKind, list []api.ReachedSession) string {
	var out []string
	for _, r := range list {
		note := "stopped"
		if r.StoppedSince != nil {
			note += " since " + r.StoppedSince.UTC().Format("2006-01-02 15:04 MST")
		}
		if r.Kind != "" {
			note = kindName(r.Kind) + "; " + note
		}
		out = append(out, fmt.Sprintf("%s (%s)", authorName(r.Principal), note))
	}
	if kind != api.KindQuestion {
		return "Not delivered to " + strings.Join(out, ", ") + "."
	}
	return "The question was not delivered to " + strings.Join(out, ", ") +
		": ask another session or your user now instead of waiting."
}
