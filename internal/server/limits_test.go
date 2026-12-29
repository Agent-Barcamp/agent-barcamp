package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestMessageSizeLimits checks the body limit of a post and the size cap
// of a thread's page, with its cursor to the rest.
func TestMessageSizeLimits(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	root := alice.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "0" + strings.Repeat("y", 10<<10)})

	var e api.Error
	if code := alice.do("POST", "/api/v1/messages", api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindNote,
		Body: strings.Repeat("x", 16<<10+1)}, &e); code != http.StatusRequestEntityTooLarge || e.Code != "too_large" ||
		!strings.Contains(e.Message, "16 KiB") {
		t.Fatalf("oversized body: %d %+v", code, e)
	}
	// six messages of 10 KiB do not fit into one page of a thread
	posted := []api.Message{root}
	for i := 1; i < 6; i++ {
		posted = append(posted, alice.fixturePost(api.PostMessageRequest{ThreadID: root.ID, Kind: api.KindNote,
			Body: strconv.Itoa(i) + strings.Repeat("y", 10<<10)}))
	}
	// an old message of 40 KiB, from before the body limit
	big := alice.fixturePost(api.PostMessageRequest{ThreadID: root.ID, Kind: api.KindNote, Body: "big"})
	if _, err := r.pool.Exec(context.Background(), `UPDATE messages SET body = $2 WHERE id = $1`, big.ID,
		strings.Repeat("z", 40<<10)); err != nil {
		t.Fatal(err)
	}

	// the newest message alone exceeds the cap: it comes cut
	first := alice.thread(root.ID, "")
	msgs := first.Messages
	if len(msgs) != 1 || msgs[0].ID != big.ID || !msgs[0].Truncated || len(msgs[0].Body) > maxHistoryBytes {
		t.Fatalf("first page: %d messages, first %s truncated=%v (%d bytes)", len(msgs), msgs[0].ID, msgs[0].Truncated, len(msgs[0].Body))
	}
	if !first.Truncated || first.NextBefore != big.Seq {
		t.Fatalf("cursor %+v", first.NextBefore)
	}

	page := alice.thread(root.ID, "before="+strconv.FormatInt(big.Seq, 10))
	if !page.Truncated || page.NextBefore == 0 || len(page.Messages) != 3 || page.Messages[0].ID != posted[5].ID {
		t.Fatalf("second page: truncated=%v next=%d with %d messages", page.Truncated, page.NextBefore, len(page.Messages))
	}
	size := 0
	for _, m := range page.Messages {
		size += len(m.Body)
		if m.Truncated {
			t.Fatalf("a message that fits came cut: %s", m.ID)
		}
	}
	if size > maxHistoryBytes {
		t.Fatalf("page of %d bytes", size)
	}
	next := page.NextBefore
	page = alice.thread(root.ID, "before="+strconv.FormatInt(next, 10))
	if page.Truncated || page.NextBefore != 0 || len(page.Messages) != 3 || page.Messages[2].ID != posted[0].ID {
		t.Fatalf("last page: truncated=%v next=%d with %d messages", page.Truncated, page.NextBefore, len(page.Messages))
	}
	// after returns only newer messages
	page = alice.thread(root.ID, "after="+strconv.FormatInt(posted[0].Seq, 10)+"&before="+strconv.FormatInt(posted[3].Seq, 10))
	if len(page.Messages) != 2 || page.Messages[0].ID != posted[2].ID || page.Messages[1].ID != posted[1].ID {
		t.Fatalf("after: %d messages", len(page.Messages))
	}
}

// TestPostRateLimit checks that a session posts at most 20 messages a
// minute, and that the refusal says when to retry.
func TestPostRateLimit(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	res := alice.registerWorkingOn("a1", "acme/api", "x")
	a := res.Session.ID
	for i := range 20 {
		alice.post(api.PostMessageRequest{SessionID: a, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: strconv.Itoa(i)})
	}
	req, _ := http.NewRequest("POST", alice.base+"/api/v1/messages", strings.NewReader(
		`{"session_id":"`+a+`","scope":{"kind":"repo","repo":"acme/api"},"kind":"note","body":"one too many"}`))
	req.Header.Set("Authorization", "Bearer "+alice.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var e api.Error
	_ = json.NewDecoder(resp.Body).Decode(&e)
	_ = resp.Body.Close()
	retry, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusTooManyRequests || e.Code != "rate_limited" || retry < 1 || retry > 60 {
		t.Fatalf("21st post: %d %+v Retry-After %q", resp.StatusCode, e, resp.Header.Get("Retry-After"))
	}
	// the person, posting without a session, is not limited by it
	alice.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "from the web"})
}
