package store

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Two migration files with one version would leave the second unapplied.
func TestMigrationVersionsUnique(t *testing.T) {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]string{}
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			t.Fatalf("%s: no version prefix", base)
		}
		if prev, dup := seen[v]; dup {
			t.Errorf("%s and %s share version %d", prev, base, v)
		}
		seen[v] = base
	}
}

func TestWebSessions(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	err := s.CreateWebSession(ctx, NewWebSession{IDHash: []byte("a"), Person: "alice", DisplayName: "Alice",
		Groups: []string{"devs"}, CSRFToken: "c", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateWebSession(ctx, NewWebSession{IDHash: []byte("old"), Person: "alice", CSRFToken: "c",
		ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	w, err := s.WebSessionByID(ctx, []byte("a"))
	if err != nil || w.Person != "alice" || w.CSRFToken != "c" || !slices.Equal(w.Groups, []string{"devs"}) {
		t.Fatalf("got %+v %v", w, err)
	}
	if _, err := s.WebSessionByID(ctx, []byte("old")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session: %v", err)
	}
	if n, err := s.DeleteExpiredWebSessions(ctx); err != nil || n != 1 {
		t.Fatalf("expired: %d %v", n, err)
	}

	// A web sign-in refreshes the groups of the person's workstations too.
	ws := mustWorkstation(t, s, "alice", "laptop")
	if err := s.SetPersonGroups(ctx, "alice", "Alice B.", []string{"ops"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetWorkstation(ctx, ws.ID)
	if !slices.Equal(got.Groups, []string{"ops"}) || got.DisplayName != "Alice B." || !got.GroupsRefreshedAt.After(ws.GroupsRefreshedAt) {
		t.Fatalf("workstation %+v", got)
	}
	w, _ = s.WebSessionByID(ctx, []byte("a"))
	if !slices.Equal(w.Groups, []string{"ops"}) {
		t.Fatalf("web session %+v", w)
	}

	if err := s.DeleteWebSession(ctx, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WebSessionByID(ctx, []byte("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("signed out: %v", err)
	}
}

func TestRefreshNext(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	ws, err := s.CreateWorkstation(ctx, NewWorkstation{Person: "alice", Name: "laptop", CredentialHash: []byte("x"),
		Groups: []string{"devs"}, RefreshToken: "rt1"})
	if err != nil {
		t.Fatal(err)
	}
	mustWorkstation(t, s, "bob", "no-token")
	if err := s.CreateWebSession(ctx, NewWebSession{IDHash: []byte("w"), Person: "carol", CSRFToken: "c",
		RefreshToken: "wrt", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	// Nothing is due before its interval.
	never := func(_ context.Context, tg RefreshTarget) (RefreshResult, error) {
		t.Fatalf("refreshed too early: %+v", tg)
		return RefreshResult{}, nil
	}
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(-time.Hour), never); err != nil || due {
		t.Fatalf("due %v %v", due, err)
	}

	later := time.Now().Add(time.Minute)
	var seen []RefreshTarget
	ok := func(_ context.Context, tg RefreshTarget) (RefreshResult, error) {
		seen = append(seen, tg)
		return RefreshResult{DisplayName: "Alice", Groups: []string{"ops"}, RefreshToken: "rt2"}, nil
	}
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, later, ok); err != nil || !due {
		t.Fatalf("due %v %v", due, err)
	}
	if len(seen) != 1 || seen[0] != (RefreshTarget{Person: "alice", RefreshToken: "rt1"}) {
		t.Fatalf("targets %+v", seen)
	}
	got, _ := s.GetWorkstation(ctx, ws.ID)
	if !slices.Equal(got.Groups, []string{"ops"}) || got.DisplayName != "Alice" {
		t.Fatalf("after refresh %+v", got)
	}
	// Refreshed just now, so not due for a cut-off in the past; bob has no
	// token and is never due.
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(-time.Second), never); err != nil || due {
		t.Fatalf("due again: %v %v", due, err)
	}

	// A failure keeps the groups and the token and postpones the next try.
	fail := func(_ context.Context, tg RefreshTarget) (RefreshResult, error) {
		if tg.RefreshToken != "rt2" {
			t.Errorf("token %q", tg.RefreshToken)
		}
		return RefreshResult{}, errors.New("provider down")
	}
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(time.Minute), fail); err != nil || !due {
		t.Fatalf("failing refresh: %v %v", due, err)
	}
	after, _ := s.GetWorkstation(ctx, ws.ID)
	if !slices.Equal(after.Groups, []string{"ops"}) || !after.GroupsRefreshedAt.Equal(got.GroupsRefreshedAt) {
		t.Fatalf("failure changed groups: %+v", after)
	}
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(-time.Second), never); err != nil || due {
		t.Fatalf("retried at once: %v %v", due, err)
	}

	// Web sessions refresh the same way; revoked workstations never.
	if due, err := s.RefreshNext(ctx, RefreshWebSessions, time.Now().Add(time.Minute), ok); err != nil || !due {
		t.Fatalf("web session: %v %v", due, err)
	}
	if err := s.RevokeWorkstation(ctx, ws.ID); err != nil {
		t.Fatal(err)
	}
	if due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(time.Hour), never); err != nil || due {
		t.Fatalf("revoked: %v %v", due, err)
	}
}

// Two replicas never refresh the same token at once.
func TestRefreshNextLocks(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if _, err := s.CreateWorkstation(ctx, NewWorkstation{Person: "alice", Name: "laptop", CredentialHash: []byte("x"),
		RefreshToken: "rt"}); err != nil {
		t.Fatal(err)
	}
	inside := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(time.Minute),
			func(context.Context, RefreshTarget) (RefreshResult, error) {
				close(inside)
				<-release
				return RefreshResult{RefreshToken: "rt2"}, nil
			})
		if err != nil {
			t.Error(err)
		}
	}()
	<-inside
	due, err := s.RefreshNext(ctx, RefreshWorkstations, time.Now().Add(time.Minute),
		func(context.Context, RefreshTarget) (RefreshResult, error) {
			t.Error("second replica got the locked row")
			return RefreshResult{}, nil
		})
	close(release)
	wg.Wait()
	if err != nil || due {
		t.Fatalf("second replica: %v %v", due, err)
	}
}

func TestListsForMine(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	wa := mustWorkstation(t, s, "alice", "a")
	wb := mustWorkstation(t, s, "bob", "b")
	sa := mustSession(t, s, wa, "s1", "acme/api")
	mustSession(t, s, wb, "s2", "acme/web")
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	post := func(person, thread string) Message {
		m, _, err := s.PostMessage(ctx, NewMessage{RoomID: room.ID, Author: api.Principal{Person: person},
			Kind: api.KindNote, Body: "hi", ThreadID: thread, ExpiresAt: time.Now().Add(time.Hour)}, everyoneWakes)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	root := post("alice", "")
	reply := post("bob", root.ID)
	post("bob", "")
	mine := post("alice", "")

	msgs, err := s.ListMessagesByAuthor(ctx, "alice", 0, 10)
	if err != nil || len(msgs) != 2 || msgs[0].ID != mine.ID || msgs[1].ID != root.ID {
		t.Fatalf("by author: %+v %v", msgs, err)
	}
	if msgs, _ := s.ListMessagesByAuthor(ctx, "alice", mine.Seq, 10); len(msgs) != 1 || msgs[0].ID != root.ID {
		t.Fatalf("page: %+v", msgs)
	}
	thread, err := s.ListThreadMessages(ctx, room.ID, root.ID, 0, 0, 10)
	if err != nil || len(thread) != 2 || thread[0].ID != reply.ID || thread[1].ID != root.ID {
		t.Fatalf("thread %+v %v", thread, err)
	}

	all, err := s.ListSessions(ctx, SessionFilter{Limit: 10})
	if err != nil || len(all) != 2 {
		t.Fatalf("sessions %+v %v", all, err)
	}
	if got, _ := s.ListSessions(ctx, SessionFilter{Repo: "acme/api", Limit: 10}); len(got) != 1 || got[0].ID != sa.ID {
		t.Fatalf("by repo %+v", got)
	}
	if got, _ := s.ListSessions(ctx, SessionFilter{Person: "bob", Limit: 10}); len(got) != 1 || got[0].Owner.Person != "bob" {
		t.Fatalf("by person %+v", got)
	}
	if got, _ := s.ListSessions(ctx, SessionFilter{Before: all[0].StartedAt, Limit: 10}); len(got) != 1 || got[0].ID != all[1].ID {
		t.Fatalf("before %+v", got)
	}
}
