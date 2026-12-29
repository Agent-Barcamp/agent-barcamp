package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// reader decides what one caller may read, remembering the access
// provider's answers for the duration of a request.
type reader struct {
	s     *Server
	ctx   context.Context
	id    auth.Identity
	repos map[string]bool
}

func (s *Server) reader(ctx context.Context, id auth.Identity) *reader {
	return &reader{s: s, ctx: ctx, id: id, repos: map[string]bool{}}
}

// repo reports whether the caller may read a repository. An in-cluster
// agent reads the repositories its service names.
func (rd *reader) repo(repo string) (bool, error) {
	if repo == "" {
		return false, nil
	}
	if ok, cached := rd.repos[repo]; cached {
		return ok, nil
	}
	if err := rd.prefetch([]string{repo}); err != nil {
		return false, err
	}
	return rd.repos[repo], nil
}

// accessParallel bounds the questions one request asks the access provider
// at a time.
const accessParallel = 8

// prefetch answers the repositories not answered yet, asking the access
// provider concurrently, so that a page of items from many repositories
// costs about one round trip per accessParallel repositories.
func (rd *reader) prefetch(repos []string) error {
	var ask []string
	for _, repo := range repos {
		if _, cached := rd.repos[repo]; !cached && repo != "" && !slices.Contains(ask, repo) {
			ask = append(ask, repo)
		}
	}
	if svc := rd.id.Service; svc != nil {
		for _, repo := range ask {
			rd.repos[repo] = svc.ReadsRepository(repo)
		}
		return nil
	}
	answers := make([]bool, len(ask))
	errs := make([]error, len(ask))
	sem := make(chan struct{}, accessParallel)
	var wg sync.WaitGroup
	for i, repo := range ask {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			answers[i], errs[i] = rd.s.Access.CanRead(rd.ctx, rd.id.Subject(), repo)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for i, repo := range ask {
		rd.repos[repo] = answers[i]
	}
	return nil
}

// unreadable lists the repositories found unreadable so far.
func (rd *reader) unreadable() []string {
	var out []string
	for repo, ok := range rd.repos {
		if !ok {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out
}

// room applies the permission rule to a room: repo rooms follow their
// repository, task rooms the repositories linked to them plus the operators
// group, the general room the operators group, and direct rooms their
// participants. An in-cluster agent reads only the rooms of the repositories
// and tickets its service names, and the direct rooms it takes part in.
func (rd *reader) room(room store.Room) (bool, error) {
	if svc := rd.id.Service; svc != nil && room.Kind != api.RoomDirect {
		return room.Kind == api.RoomRepo && svc.ReadsRepository(room.Key) ||
			room.Kind == api.RoomTask && svc.ReadsTicket(room.Key), nil
	}
	switch room.Kind {
	case api.RoomRepo:
		return rd.repo(room.Key)
	case api.RoomTask:
		if rd.s.isOperator(rd.id) {
			return true, nil
		}
		repos, err := rd.s.Store.RoomRepos(rd.ctx, room.ID)
		if err != nil {
			return false, err
		}
		for _, repo := range repos {
			if ok, err := rd.repo(repo); ok || err != nil {
				return ok, err
			}
		}
		return false, nil
	case api.RoomGeneral:
		return rd.general(), nil
	case api.RoomDirect:
		people, err := rd.s.Store.DirectParticipants(rd.ctx, room.ID)
		return slices.Contains(people, rd.id.Person), err
	}
	return false, nil
}

// general reports whether the caller may read the general room.
func (rd *reader) general() bool {
	return rd.s.isOperator(rd.id)
}

// session reports whether the caller may read a session's metadata: their
// own, or one that worked in a repository they may read, or any for
// operators. Its turns and summary have rules of their own (transcript).
func (rd *reader) session(sess store.Session) (bool, error) {
	if rd.id.Owns(sess.Owner.Person) || rd.s.isOperator(rd.id) {
		return true, nil
	}
	repos := sessionRepos(sess)
	if err := rd.prefetch(repos); err != nil {
		return false, err
	}
	return slices.ContainsFunc(repos, func(repo string) bool { return rd.repos[repo] }), nil
}

// sessionRepos are the repositories whose readers may read a session.
func sessionRepos(sess store.Session) []string {
	if len(sess.Repos) == 0 && sess.Repo != "" {
		return []string{sess.Repo}
	}
	return sess.Repos
}

// transcript reports whether the caller may read a turn, or a summary,
// whose owner is owner: their own, or one whose repositories they may all
// read. A turn that touched no repository, and a summary made from such a
// turn (unscoped), are read besides the owner only by the operators group,
// which reads no repository through its membership. In-cluster agents read
// transcripts only if their service grants it, and then only of the
// repositories their service names.
func (rd *reader) transcript(owner string, repos []string, unscoped bool) (bool, error) {
	if svc := rd.id.Service; svc != nil && !svc.ReadTranscripts {
		return false, nil
	}
	if rd.id.Owns(owner) {
		return true, nil
	}
	if (len(repos) == 0 || unscoped) && !rd.s.isOperator(rd.id) {
		return false, nil
	}
	if err := rd.prefetch(repos); err != nil {
		return false, err
	}
	for _, repo := range repos {
		if !rd.repos[repo] {
			return false, nil
		}
	}
	return true, nil
}

// ownSession loads a session the caller acts as. Sessions act as their
// person, so any of the person's workstations may act for it; an in-cluster
// agent acts only for the sessions of its own service. It answers the
// request itself when it returns false.
func (s *Server) ownSession(w http.ResponseWriter, r *http.Request, id auth.Identity, sessionID string) (store.Session, bool) {
	if !validID(sessionID) {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return store.Session{}, false
	}
	sess, err := s.Store.GetSession(r.Context(), sessionID)
	if err != nil {
		s.fail(w, r, err)
		return store.Session{}, false
	}
	if !ownsSession(id, sess) {
		writeError(w, http.StatusForbidden, "forbidden", "not your session")
		return store.Session{}, false
	}
	return sess, true
}

// ownsSession reports whether the caller acts for the session.
func ownsSession(id auth.Identity, sess store.Session) bool {
	return sess.Owner.Person == id.Person && (id.Service == nil || sess.WorkstationID == id.WorkstationID)
}

// Join refusals.
var (
	errForbidden = errors.New("forbidden")
	errUnknown   = errors.New("unknown to the provider")
	errBadKind   = errors.New("rooms of this kind cannot be joined")
)

// joinRoom joins a session to the room of kind and key after checking that
// the provider knows the key and the session's person may read the room.
func (s *Server) joinRoom(ctx context.Context, rd *reader, sess store.Session, kind api.RoomKind, key string) (store.Room, error) {
	var room store.Room
	switch kind {
	case api.RoomRepo:
		ok, err := rd.repo(key)
		if err != nil {
			return room, err
		}
		if !ok {
			exists, err := s.Access.RepoExists(ctx, key)
			if err != nil {
				return room, err
			}
			if !exists {
				return room, errUnknown
			}
			return room, errForbidden
		}
		if room, err = s.Store.EnsureRoom(ctx, api.RoomRepo, key, ""); err != nil {
			return room, err
		}
	case api.RoomTask:
		var err error
		if room, err = s.taskRoom(ctx, rd, sess, key); err != nil {
			return room, err
		}
	case api.RoomGeneral:
		if key != s.cfg.GeneralRoom {
			return room, errUnknown
		}
		if !rd.general() {
			return room, errForbidden
		}
		var err error
		if room, err = s.Store.EnsureRoom(ctx, api.RoomGeneral, s.cfg.GeneralRoom, ""); err != nil {
			return room, err
		}
	default:
		return room, errBadKind
	}
	return room, s.Store.Join(ctx, room, sess, s.cfg.RoomLimit)
}

// taskRoom returns the open room of a ticket the session may join. A room
// closed for idleness reopens while its ticket is not done; the room of a
// done ticket closes.
func (s *Server) taskRoom(ctx context.Context, rd *reader, sess store.Session, key string) (store.Room, error) {
	task, err := s.Tasks.Lookup(ctx, key)
	if err != nil {
		return store.Room{}, err
	}
	if !task.Exists {
		return store.Room{}, errUnknown
	}
	allowed := s.isOperator(rd.id) || rd.id.Service.ReadsTicket(key)
	if !allowed && rd.id.Service == nil {
		if allowed, err = rd.repo(sess.Repo); err != nil {
			return store.Room{}, err
		}
	}
	existing, err := s.Store.RoomByKey(ctx, api.RoomTask, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return store.Room{}, err
	case !allowed:
		if allowed, err = rd.room(existing); err != nil {
			return store.Room{}, err
		}
	}
	if !allowed {
		return store.Room{}, errForbidden
	}
	room, err := s.Store.EnsureRoom(ctx, api.RoomTask, key, "")
	if err != nil {
		return room, err
	}
	if task.Done {
		if _, err := s.Store.CloseRoom(ctx, room.ID, s.cfg.TaskRetention); err != nil {
			return room, err
		}
		return room, store.ErrRoomClosed
	}
	if room.ClosedAt != nil {
		return s.Store.ReopenRoom(ctx, room.ID)
	}
	return room, nil
}

// joinRefusal explains why joining the room of kind and key failed with
// err: the HTTP status, an error code and a reason for people. ok is false
// for errors that are not refusals.
func (s *Server) joinRefusal(kind api.RoomKind, key string, err error) (status int, code, reason string, ok bool) {
	switch {
	case errors.Is(err, errBadKind):
		return http.StatusBadRequest, "bad_request", "rooms of kind " + strconv.Quote(string(kind)) +
			" cannot be joined; kind must be repo, task or general", true
	case errors.Is(err, errForbidden):
		return http.StatusForbidden, "forbidden", "you may not read this " + string(kind), true
	case errors.Is(err, errUnknown) && kind == api.RoomTask && !providers.ValidKey(s.Tasks, key):
		return http.StatusNotFound, "not_found", "the server's task provider takes keys matching " +
			s.Tasks.KeyPattern().String() + ", and " + strconv.Quote(key) + " does not", true
	case errors.Is(err, errUnknown):
		return http.StatusNotFound, "not_found", "the provider does not know this " + string(kind), true
	case errors.Is(err, store.ErrRoomLimit):
		return http.StatusTooManyRequests, "room_limit",
			"the session joined " + strconv.Itoa(s.cfg.RoomLimit) + " repo and task rooms; leave one first", true
	case errors.Is(err, store.ErrRoomClosed):
		return http.StatusConflict, "room_closed", "the ticket is done and its room closed", true
	}
	return 0, "", "", false
}

// autoJoin joins a session to the rooms its helper proposes, as far as
// the server's providers know their keys and permissions allow, and
// returns the refused ones. Rooms with an empty key are skipped, except
// general, whose key defaults to the configured name. Provider failures
// are logged and skipped: registration must not fail because a provider
// is down.
func (s *Server) autoJoin(ctx context.Context, rd *reader, sess store.Session, rooms []api.RoomRef) []api.RefusedRoom {
	var refused []api.RefusedRoom
	for _, ref := range rooms {
		key := strings.TrimSpace(ref.Key)
		switch {
		case ref.Kind == api.RoomGeneral && key == "":
			key = s.cfg.GeneralRoom
			if !rd.general() {
				// general is for its group; others skip it silently
				continue
			}
		case key == "":
			continue
		}
		_, err := s.joinRoom(ctx, rd, sess, ref.Kind, key)
		if err == nil {
			continue
		}
		if _, code, reason, ok := s.joinRefusal(ref.Kind, key, err); ok {
			refused = append(refused, api.RefusedRoom{RoomRef: api.RoomRef{Kind: ref.Kind, Key: key}, Code: code, Reason: reason})
			continue
		}
		s.Log.Warn("automatic room join failed", "session", sess.ID, "kind", ref.Kind, "key", key, "err", err)
	}
	return refused
}

// withOnline turns stored rooms into API rooms with their online counts.
func (s *Server) withOnline(ctx context.Context, rooms []store.Room) ([]api.Room, error) {
	ids := make([]string, len(rooms))
	for i, r := range rooms {
		ids[i] = r.ID
	}
	counts, err := s.Store.OnlineCounts(ctx, ids, time.Now().Add(-offlineAfter))
	if err != nil {
		return nil, err
	}
	out := make([]api.Room, len(rooms))
	for i, r := range rooms {
		out[i] = r.Room
		out[i].Online = counts[r.ID]
	}
	return out, nil
}
