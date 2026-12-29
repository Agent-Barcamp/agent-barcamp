package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// webLink is what a link to the server's web UI points at: a session (a
// turn or a page of its turns), a message or thread, or a page the tools
// cannot open, named by Page.
type webLink struct {
	Session string
	Turn    int64
	// FromTurn is the first turn of a page of the session's turns
	// (?page=).
	FromTurn int64
	// Thread is the root of a thread (?thread=), Message a message
	// (/messages/<id> or #m-<id>).
	Thread  string
	Message string
	// Page names another page of the web UI: "search", "sessions",
	// "responsibilities", "rooms", "me", "home" or "admin".
	Page string
}

// webTurnsPerPage is how many turns one session page of the web UI shows.
const webTurnsPerPage = 25

// isLink reports whether a tool argument is a URL rather than an id.
func isLink(ref string) bool {
	return strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://")
}

// msgTag matches the tag that frames a peer message, [barcamp:msg:<id>].
var msgTag = regexp.MustCompile(`^\[?barcamp:msg:([0-9a-fA-F-]{36})\]?$`)

// tagID returns the message id of a tag or an id, and "" otherwise.
func tagID(ref string) string {
	ref = strings.TrimSpace(ref)
	if m := msgTag.FindStringSubmatch(ref); m != nil {
		return m[1]
	}
	return ""
}

// stripTag turns a [barcamp:msg:<id>] tag into its id and leaves anything
// else as it is.
func stripTag(ref string) string {
	if id := tagID(ref); id != "" {
		return id
	}
	return strings.TrimSpace(ref)
}

// parseLink reads a web UI link of the server this helper is enrolled
// with. Links of other hosts are refused: the tools never fetch a URL,
// they only take the ids out of one.
func (s *server) parseLink(ctx context.Context, ref string) (webLink, error) {
	var l webLink
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return l, fmt.Errorf("%q is not a valid link: %w", ref, err)
	}
	var st api.Status
	if err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/status", nil, &st); err != nil {
		return l, err
	}
	srv, err := url.Parse(st.Server)
	if st.Server == "" || err != nil {
		return l, errors.New("this machine is not signed in to an Agent Barcamp server, so it cannot open links")
	}
	if !strings.EqualFold(u.Host, srv.Host) {
		return l, fmt.Errorf("%s is not the Agent Barcamp server this machine is signed in to (%s); only its links can be opened", u.Host, srv.Host)
	}
	return readLink(u)
}

// readLink takes the ids out of a web UI link.
func readLink(u *url.URL) (webLink, error) {
	var l webLink
	q := u.Query()
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch {
	case len(parts) == 2 && parts[0] == "sessions":
		l.Session = parts[1]
		if seq, ok := strings.CutPrefix(u.Fragment, "turn-"); ok {
			l.Turn, _ = strconv.ParseInt(seq, 10, 64)
		}
		if l.Turn == 0 {
			l.Turn, _ = strconv.ParseInt(q.Get("turn"), 10, 64)
		}
		if page, _ := strconv.ParseInt(q.Get("page"), 10, 64); page > 0 && l.Turn == 0 {
			l.FromTurn = (page-1)*webTurnsPerPage + 1
		}
	case len(parts) == 2 && parts[0] == "messages":
		l.Message = parts[1]
		if id, ok := strings.CutPrefix(u.Fragment, "m-"); ok && id != "" {
			l.Message = id
		}
	// links of servers before 0.18.0, which still stand in messages and
	// tickets
	case len(parts) >= 2 && parts[0] == "rooms":
		if len(parts) == 4 && parts[2] == "threads" {
			l.Thread = parts[3]
		}
		if t := q.Get("thread"); t != "" {
			l.Thread = t
		}
		if id, ok := strings.CutPrefix(u.Fragment, "m-"); ok && id != "" {
			l.Message = id
		}
		if l.Thread == "" && l.Message == "" {
			l.Page = "rooms"
		}
	case len(parts) == 1 && parts[0] == "search":
		l.Page = "search"
	case len(parts) == 1 && (parts[0] == "sessions" || parts[0] == "rooms" || parts[0] == "responsibilities" || parts[0] == "me" || parts[0] == "admin"):
		l.Page = parts[0]
	case len(parts) == 1 && parts[0] == "":
		l.Page = "home"
	default:
		return l, fmt.Errorf("%s is not a link to a session or message", u)
	}
	return l, nil
}

// pageHint says which tool reads what a web UI page shows.
func pageHint(page string) error {
	switch page {
	case "search":
		return errors.New("that is a link to the search page: search with barcamp_search and its query")
	case "sessions":
		return errors.New("that is a link to the session list: search with barcamp_search, or list who is online with barcamp_presence")
	case "responsibilities":
		return errors.New("that is a link to the responsibilities page: ask who is responsible for a scope with barcamp_who")
	case "rooms":
		return errors.New("that link names no message: read the messages about something with barcamp_history scope=<scope>")
	default:
		return errors.New("that is a link to a person's overview: list what waits for you with barcamp_inbox")
	}
}

// messageID reads a message argument: an id, a [barcamp:msg:<id>] tag or a
// web UI link to a message or thread.
func (s *server) messageID(ctx context.Context, ref string) (string, error) {
	id := stripTag(ref)
	if isLink(id) {
		l, err := s.parseLink(ctx, id)
		switch {
		case err != nil:
			return "", err
		case l.Session != "":
			return "", errors.New("that is a link to a session: read it with barcamp_session")
		case l.Page != "":
			return "", pageHint(l.Page)
		}
		id = cmp.Or(l.Message, l.Thread)
	}
	if id == "" {
		return "", errors.New("message is empty")
	}
	return id, nil
}

// sessionLinks replaces web UI links and message tags in barcamp_session's
// session and message arguments by the ids they hold; a link to a turn or
// a page of turns selects it.
func (s *server) sessionLinks(ctx context.Context, in *SessionInput) error {
	in.Message = stripTag(in.Message)
	in.Session = stripTag(in.Session)
	if id := tagID(in.Session); id != "" {
		in.Session, in.Message = "", id
	}
	for _, ref := range []*string{&in.Session, &in.Message} {
		if !isLink(*ref) {
			continue
		}
		l, err := s.parseLink(ctx, *ref)
		if err != nil {
			return err
		}
		*ref = ""
		switch {
		case l.Page != "":
			return pageHint(l.Page)
		case l.Session != "":
			in.Session = l.Session
			if l.Turn > 0 && in.FromTurn == 0 {
				in.FromTurn = l.Turn
				if in.Turns == 0 {
					in.Turns = 1
				}
			}
			if l.FromTurn > 0 && in.FromTurn == 0 {
				in.FromTurn = l.FromTurn
			}
		case l.Message != "":
			in.Message = l.Message
		default:
			in.Message = l.Thread
		}
	}
	return nil
}
