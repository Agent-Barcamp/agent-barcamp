package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// webLink is what a link to the server's web UI points at: a session (and
// a turn of it), a room (and a message in it) or the search page.
type webLink struct {
	Session string
	Turn    int64
	Room    string
	Message string
	Search  bool
}

// isLink reports whether a tool argument is a URL rather than an id.
func isLink(ref string) bool {
	return strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://")
}

// parseLink reads a web UI link of the server this helper is enrolled
// with. Links of other hosts are refused: the tools never fetch a URL,
// they only take the ids out of one.
func (s *server) parseLink(ctx context.Context, ref string) (webLink, error) {
	var l webLink
	u, err := url.Parse(ref)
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
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch {
	case len(parts) == 2 && parts[0] == "sessions":
		l.Session = parts[1]
		if seq, ok := strings.CutPrefix(u.Fragment, "turn-"); ok {
			l.Turn, _ = strconv.ParseInt(seq, 10, 64)
		}
	case len(parts) >= 2 && parts[0] == "rooms":
		l.Room = parts[1]
		if len(parts) == 4 && parts[2] == "threads" {
			l.Message = parts[3]
		}
		if id, ok := strings.CutPrefix(u.Fragment, "m-"); ok && id != "" {
			l.Message = id
		}
	case len(parts) == 1 && parts[0] == "search":
		l.Search = true
	default:
		return l, fmt.Errorf("%s is not a link to a session, room or message", ref)
	}
	return l, nil
}

// sessionLinks replaces web UI links in barcamp_session's session and
// message arguments by the ids they hold; a link to a turn selects it.
func (s *server) sessionLinks(ctx context.Context, in *SessionInput) error {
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
		case l.Search:
			return errors.New("that is a link to the search page: search with barcamp_search and its query")
		case l.Session != "":
			in.Session = l.Session
			if l.Turn > 0 && in.FromTurn == 0 {
				in.FromTurn = l.Turn
				if in.Turns == 0 {
					in.Turns = 1
				}
			}
		case l.Message != "":
			in.Message = l.Message
		default:
			return errors.New("that is a link to a room: read it with barcamp_history")
		}
	}
	return nil
}
