package store

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

type recordingPublisher struct {
	mu   sync.Mutex
	seqs []int64
}

func (p *recordingPublisher) Publish(_ context.Context, _ pgx.Tx, seq int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seqs = append(p.seqs, seq)
	return nil
}

func newStore(t *testing.T) (*Store, *recordingPublisher) {
	t.Helper()
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	pub := &recordingPublisher{}
	s := New(pool, pub)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if err := s.EnsurePartitions(ctx, time.Now(), 2); err != nil {
		t.Fatal(err)
	}
	return s, pub
}

func mustWorkstation(t *testing.T, s *Store, person, name string) Workstation {
	t.Helper()
	w, err := s.CreateWorkstation(context.Background(), NewWorkstation{
		Person: person, DisplayName: person, Name: name, CredentialHash: []byte(person + "/" + name)})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func mustSession(t *testing.T, s *Store, w Workstation, id, repo string) Session {
	t.Helper()
	sess, err := s.RegisterSession(context.Background(), w, NewSession{
		Harness: api.HarnessClaudeCode, HarnessSessionID: id, Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestWorkstations(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "laptop")

	_, err := s.CreateWorkstation(ctx, NewWorkstation{Person: "alice", Name: "laptop", CredentialHash: []byte("x")})
	if !errors.Is(err, ErrNameTaken) {
		t.Fatalf("want ErrNameTaken, got %v", err)
	}
	w2, err := s.CreateWorkstation(ctx, NewWorkstation{Person: "alice", Name: "laptop", CredentialHash: []byte("y"), Replace: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkstationByCredential(ctx, []byte("alice/laptop")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replaced credential still works: %v", err)
	}
	got, err := s.WorkstationByCredential(ctx, []byte("y"))
	if err != nil || got.ID != w2.ID || got.LastSeenAt == nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	list, _ := s.ListWorkstations(ctx, "alice")
	if len(list) != 1 || list[0].ID != w2.ID {
		t.Fatalf("list %+v", list)
	}

	sess := mustSession(t, s, w2, "h1", "")
	if err := s.RevokeWorkstation(ctx, w2.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeWorkstation(ctx, w.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoking a revoked workstation: %v", err)
	}
	if got, _ := s.GetSession(ctx, sess.ID); got.State != api.StateEnded {
		t.Fatalf("revocation left session %s", got.State)
	}

	d1, err := s.EnsureDevWorkstation(ctx, "dave", []string{"ops"})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s.EnsureDevWorkstation(ctx, "dave", []string{"admins"})
	if err != nil || d1.ID != d2.ID || !slices.Equal(d2.Groups, []string{"admins"}) {
		t.Fatalf("dev workstation %+v %+v %v", d1, d2, err)
	}
}

func TestSessionsAndRooms(t *testing.T) {
	s, pub := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "laptop")
	sess := mustSession(t, s, w, "h1", "acme/api")
	if sess.WorkstationID != w.ID || sess.State != api.StateIdle || sess.Owner.Person != "alice" {
		t.Fatalf("session %+v", sess)
	}
	again := mustSession(t, s, w, "h1", "acme/web")
	if again.ID != sess.ID || again.Repo != "acme/web" {
		t.Fatalf("re-register %+v", again)
	}
	busy := api.StateBusy
	attrs := []api.Attribute{{Name: "branch", Value: "feat/x", Visibility: api.VisibleToReaders}}
	upd, err := s.UpdateSession(ctx, sess.ID, SessionUpdate{State: &busy, Attributes: &attrs})
	if err != nil || upd.State != busy || api.AttributeValue(upd.Attributes, "branch") != "feat/x" {
		t.Fatalf("update %+v %v", upd, err)
	}
	if len(pub.seqs) != 3 {
		t.Fatalf("want 3 presence events, got %v", pub.seqs)
	}

	r1, err := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	if err != nil {
		t.Fatal(err)
	}
	r1b, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	if r1.ID != r1b.ID {
		t.Fatal("EnsureRoom created twice")
	}
	task, _ := s.EnsureRoom(ctx, api.RoomTask, "PROJ-1", "")
	r3, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/three", "")

	sess, _ = s.GetSession(ctx, sess.ID)
	if err := s.Join(ctx, r1, sess, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Join(ctx, r1, sess, 2); err != nil {
		t.Fatalf("joining twice: %v", err)
	}
	if err := s.Join(ctx, task, sess, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.Join(ctx, r3, sess, 2); !errors.Is(err, ErrRoomLimit) {
		t.Fatalf("want ErrRoomLimit, got %v", err)
	}
	gen, _ := s.EnsureRoom(ctx, api.RoomGeneral, "general", "")
	if err := s.Join(ctx, gen, sess, 2); err != nil {
		t.Fatalf("general does not count against the limit: %v", err)
	}
	repos, _ := s.RoomRepos(ctx, task.ID)
	if !slices.Equal(repos, []string{"acme/web"}) {
		t.Fatalf("task repos %v", repos)
	}
	rooms, _ := s.SessionRooms(ctx, sess.ID)
	if len(rooms) != 3 {
		t.Fatalf("session rooms %+v", rooms)
	}
	counts, err := s.OnlineCounts(ctx, []string{r1.ID, r3.ID}, time.Now().Add(-time.Minute))
	if err != nil || counts[r1.ID] != 1 || counts[r3.ID] != 0 {
		t.Fatalf("online %v %v", counts, err)
	}
	if err := s.Leave(ctx, r1.ID, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Leave(ctx, r1.ID, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("leave twice: %v", err)
	}
	ended, err := s.EndSession(ctx, sess.ID)
	if err != nil || ended.State != api.StateEnded || ended.EndedAt == nil {
		t.Fatalf("end %+v %v", ended, err)
	}
	if m, _ := s.Members(ctx, task.ID, time.Time{}); len(m) != 0 {
		t.Fatalf("ended session still a member: %+v", m)
	}
}

func everyoneWakes(_ Room, members []Session, msg Message) []api.Delivery {
	var out []api.Delivery
	for _, m := range members {
		if m.ID != msg.Author.SessionID {
			out = append(out, api.Delivery{SessionID: m.ID, Urgency: api.UrgencyWake})
		}
	}
	return out
}

func TestMessagesEventsAndDeletion(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	wa := mustWorkstation(t, s, "alice", "a")
	wb := mustWorkstation(t, s, "bob", "b")
	sa := mustSession(t, s, wa, "ha", "acme/api")
	sb := mustSession(t, s, wb, "hb", "acme/api")
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	for _, sess := range []Session{sa, sb} {
		if err := s.Join(ctx, room, sess, 10); err != nil {
			t.Fatal(err)
		}
	}
	start, _ := s.MaxEventSeq(ctx)

	post := func(body, key string) (Message, bool) {
		t.Helper()
		m, existing, err := s.PostMessage(ctx, NewMessage{
			RoomID: room.ID, Author: api.Principal{Person: "alice", SessionID: sa.ID},
			Kind: api.KindQuestion, Body: body, Mentions: []string{sb.ID},
			ExpiresAt: time.Now().Add(time.Hour), IdempotencyKey: key,
		}, everyoneWakes)
		if err != nil {
			t.Fatal(err)
		}
		return m, existing
	}
	m1, existing := post("hello", "k1")
	if existing || m1.Body != "hello" || m1.Author.SessionID != sa.ID || !slices.Equal(m1.Mentions, []string{sb.ID}) {
		t.Fatalf("m1 %+v %v", m1, existing)
	}
	again, existing := post("hello again", "k1")
	if !existing || again.ID != m1.ID || again.Body != "hello" {
		t.Fatalf("idempotent repeat %+v %v", again, existing)
	}
	m2, _ := post("second", "")

	evB, err := s.EventsFor(ctx, wb.ID, start, math.MaxInt64, 100)
	if err != nil {
		t.Fatal(err)
	}
	// A question that mentions bob's session also changes bob's inbox.
	if len(evB) != 4 || evB[1].Type != api.EventInboxChanged || evB[3].Type != api.EventInboxChanged {
		t.Fatalf("bob's events %+v", evB)
	}
	evB = slices.DeleteFunc(evB, func(e api.Event) bool { return e.Type == api.EventInboxChanged })
	if len(evB) != 2 || evB[0].Message.ID != m1.ID || evB[1].Message.ID != m2.ID {
		t.Fatalf("bob's events %+v", evB)
	}
	if len(evB[0].Deliveries) != 1 || evB[0].Deliveries[0] != (api.Delivery{SessionID: sb.ID, Urgency: api.UrgencyWake}) {
		t.Fatalf("bob's deliveries %+v", evB[0].Deliveries)
	}
	evA, _ := s.EventsFor(ctx, wa.ID, start, math.MaxInt64, 100)
	if len(evA) != 2 || len(evA[0].Deliveries) != 0 {
		t.Fatalf("alice's events %+v", evA)
	}

	wakes, err := s.UnackedWakes(ctx, wb.ID, evB[1].Seq)
	if err != nil || len(wakes) != 2 {
		t.Fatalf("unacked %+v %v", wakes, err)
	}
	if err := s.Ack(ctx, m1.ID, sb.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Ack(ctx, m1.ID, sa.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ack without delivery: %v", err)
	}
	wakes, _ = s.UnackedWakes(ctx, wb.ID, evB[1].Seq)
	if len(wakes) != 1 || wakes[0].Message.ID != m2.ID {
		t.Fatalf("unacked after ack %+v", wakes)
	}

	page, _ := s.ListMessages(ctx, room.ID, 0, 0, 1)
	if len(page) != 1 || page[0].ID != m2.ID {
		t.Fatalf("page 1 %+v", page)
	}
	page, _ = s.ListMessages(ctx, room.ID, page[0].Seq, 0, 10)
	if len(page) != 1 || page[0].ID != m1.ID {
		t.Fatalf("page 2 %+v", page)
	}

	if err := s.DeleteMessage(ctx, m1.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMessage(ctx, m1.ID, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
	if _, err := s.GetMessage(ctx, m1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted message still there: %v", err)
	}
	ts, err := s.GetTombstone(ctx, m1.ID)
	if err != nil || ts.Owner != "alice" || ts.DeletedBy != "alice" || ts.RoomID != room.ID {
		t.Fatalf("tombstone %+v %v", ts, err)
	}
	evB, _ = s.EventsFor(ctx, wb.ID, start, math.MaxInt64, 100)
	if n := len(evB); n != 5 || evB[n-1].Type != api.EventInboxChanged {
		t.Fatalf("a deleted question does not change bob's inbox: %+v", evB)
	}
	evB = slices.DeleteFunc(evB, func(e api.Event) bool { return e.Type == api.EventInboxChanged })
	if len(evB) != 2 || evB[0].Message.ID != m2.ID || evB[1].Type != api.EventMessageRetracted || evB[1].MessageID != m1.ID {
		t.Fatalf("events after deletion %+v", evB)
	}
	// The idempotency key is free again once its message is gone.
	m3, existing := post("fresh", "k1")
	if existing || m3.ID == m1.ID {
		t.Fatalf("key reuse after deletion %+v %v", m3, existing)
	}
}

func TestCursorExpiryAndPrune(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	mustSession(t, s, w, "h", "")
	first, _ := s.MaxEventSeq(ctx)
	mustSession(t, s, w, "h2", "")
	if exp, err := s.CursorExpired(ctx, first-1, 24*time.Hour); err != nil || exp {
		t.Fatalf("fresh cursor expired: %v %v", exp, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE events SET at = now() - interval '25 hours' WHERE seq <= $1`, first); err != nil {
		t.Fatal(err)
	}
	if exp, _ := s.CursorExpired(ctx, first-1, 24*time.Hour); !exp {
		t.Fatal("cursor before old events should expire")
	}
	if err := s.Prune(ctx, 24*time.Hour, 365*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if exp, _ := s.CursorExpired(ctx, first-1, 24*time.Hour); !exp {
		t.Fatal("cursor below the horizon should expire")
	}
	if exp, _ := s.CursorExpired(ctx, first, 24*time.Hour); exp {
		t.Fatal("cursor at the horizon should not expire")
	}
}

func TestPartitionsRetentionAndClose(t *testing.T) {
	s, pub := newStore(t)
	ctx := context.Background()
	old := time.Now().AddDate(0, -3, 0)
	if err := s.EnsurePartitions(ctx, old, 0); err != nil {
		t.Fatal(err)
	}
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	repo, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	task, _ := s.EnsureRoom(ctx, api.RoomTask, "PROJ-1", "")
	none := func(Room, []Session, Message) []api.Delivery { return nil }
	for _, r := range []Room{repo, task} {
		if _, _, err := s.PostMessage(ctx, NewMessage{RoomID: r.ID, Author: api.Principal{Person: "alice", SessionID: sess.ID},
			Kind: api.KindNote, Body: "x", ExpiresAt: time.Now().Add(-time.Minute)}, none); err != nil {
			t.Fatal(err)
		}
	}
	// One message in the old partition, already expired.
	if _, err := s.pool.Exec(ctx, `INSERT INTO messages (id, room_id, author_person, kind, body, created_at, expires_at)
		VALUES (gen_random_uuid(), $1, 'alice', 'note', 'old', $2, $2)`, repo.ID, old); err != nil {
		t.Fatal(err)
	}
	if dropped, _ := s.DropEmptyPartitions(ctx, time.Now()); !slices.Equal(dropped,
		[]string{partitionName("turn_chunks", monthStart(old)), partitionName("turns", monthStart(old))}) {
		t.Fatalf("dropped %v, want only the empty turns and chunks partitions", dropped)
	}
	n, err := s.DeleteExpiredMessages(ctx)
	if err != nil || n != 2 {
		t.Fatalf("deleted %d, %v; want the repo messages, not the open task room's", n, err)
	}
	dropped, err := s.DropEmptyPartitions(ctx, time.Now())
	if err != nil || !slices.Equal(dropped, []string{partitionName("messages", monthStart(old))}) {
		t.Fatalf("dropped %v, %v", dropped, err)
	}

	before := len(pub.seqs)
	closed, err := s.CloseRoom(ctx, task.ID, -time.Second)
	if err != nil || !closed {
		t.Fatalf("close %v %v", closed, err)
	}
	if closed, _ := s.CloseRoom(ctx, task.ID, time.Hour); closed {
		t.Fatal("closed twice")
	}
	if len(pub.seqs) != before+1 {
		t.Fatal("no room.closed event")
	}
	if _, _, err := s.PostMessage(ctx, NewMessage{RoomID: task.ID, Author: api.Principal{Person: "alice"},
		Kind: api.KindNote, Body: "late", ExpiresAt: time.Now()}, none); !errors.Is(err, ErrRoomClosed) {
		t.Fatalf("post to closed room: %v", err)
	}
	if n, _ := s.DeleteExpiredMessages(ctx); n != 1 {
		t.Fatalf("closed task room's message not expired: %d", n)
	}
	idle, _ := s.IdleTaskRooms(ctx, time.Now().Add(time.Hour))
	open, _ := s.OpenTaskRooms(ctx)
	if len(idle) != 0 || len(open) != 0 {
		t.Fatalf("closed room listed: %v %v", idle, open)
	}
}

func TestJobLock(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	ran, err := s.WithJobLock(ctx, func(ctx context.Context) error {
		inner, err := s.WithJobLock(ctx, func(context.Context) error { return nil })
		if inner || err != nil {
			t.Errorf("nested job ran: %v %v", inner, err)
		}
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("job did not run: %v %v", ran, err)
	}
}

func TestHandleVocabulary(t *testing.T) {
	s, _ := newStore(t)
	var n, bad int
	err := s.pool.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER(WHERE phrase !~ '^[a-z]+-[a-z]+$'
 OR phrase ~ '(^|-)(rosa|luna|clara|serena)(-|$)' OR phrase IN ('ming-yue','qing-shan','stille-bach','nube-blanco')) FROM handle_pairs`).Scan(&n, &bad)
	if err != nil || bad != 0 || n < 9000 {
		t.Fatalf("%d phrases, %d invalid: %v", n, bad, err)
	}
	t.Logf("%d distinct handles", 99*n)
	for _, phrase := range []string{"quiet-creek", "stiller-bach", "stille-quelle", "stilles-feuer", "lac-calme", "nube-blanca", "pinho-verde", "fiamma-calda", "api-hangat", "shiroi-kumo", "bai-yun"} {
		var found bool
		if err := s.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM handle_pairs WHERE phrase=$1)", phrase).Scan(&found); err != nil || !found {
			t.Fatalf("missing %s: %v", phrase, err)
		}
	}
}
