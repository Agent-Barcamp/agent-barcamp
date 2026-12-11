package fanout

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

func TestHubDropsWhenFull(t *testing.T) {
	var h Hub
	ch, cancel := h.Subscribe()
	for i := range 100 {
		h.Broadcast(int64(i))
	}
	if len(ch) != cap(ch) {
		t.Fatalf("buffer %d of %d", len(ch), cap(ch))
	}
	cancel()
	for len(ch) > 0 {
		<-ch
	}
	h.Broadcast(1)
	if len(ch) != 0 {
		t.Fatal("signal after unsubscribing")
	}
}

// TestPostgres checks that a notification committed through one pool
// reaches the subscribers of a listener on another, and that a rolled-back
// one does not.
//
// Schemas do not isolate notification channels, so the tests of other
// packages running against the same database announce their own sequence
// numbers on it. This test announces random ones and ignores all others.
func TestPostgres(t *testing.T) {
	url := testdb.URL(t)
	defer watchdog(t, time.Minute)()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	listenPool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer listenPool.Close()
	publishPool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer publishPool.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	listener := NewPostgres(listenPool, log)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = listener.Run(ctx)
	}()
	// The listener holds a pooled connection until Run returns, and closing
	// the pool waits for it, so stop the listener first, also on failure.
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-listener.Ready():
	case <-ctx.Done():
		t.Fatal("listener not ready")
	}
	ch, unsubscribe := listener.Subscribe()
	defer unsubscribe()

	rolledBack := rand.Int64N(1<<62) + 1<<40
	committed := rolledBack + 1
	publisher := NewPostgres(publishPool, log)
	tx, err := publishPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := publisher.Publish(ctx, tx, rolledBack); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	if err := pgx.BeginFunc(ctx, publishPool, func(tx pgx.Tx) error { return publisher.Publish(ctx, tx, committed) }); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case seq := <-ch:
			switch seq {
			case rolledBack:
				t.Fatal("the rolled-back notification arrived")
			case committed:
				return
			}
		case <-timeout:
			t.Fatal("no notification")
		}
	}
}

// watchdog ends the test binary with every goroutine's stack unless the
// returned function is called within d, so a hang shows where it is long
// before the test timeout.
func watchdog(t *testing.T, d time.Duration) func() {
	timer := time.AfterFunc(d, func() {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		fmt.Fprintf(os.Stderr, "%s did not finish within %s:\n%s\n", t.Name(), d, buf)
		os.Exit(2)
	})
	return func() { timer.Stop() }
}
