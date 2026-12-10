package fanout

import (
	"context"
	"io"
	"log/slog"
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
func TestPostgres(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithCancel(context.Background())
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
	<-listener.Ready()
	ch, unsubscribe := listener.Subscribe()
	defer unsubscribe()

	publisher := NewPostgres(publishPool, log)
	tx, err := publishPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := publisher.Publish(ctx, tx, 41); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	if err := pgx.BeginFunc(ctx, publishPool, func(tx pgx.Tx) error { return publisher.Publish(ctx, tx, 42) }); err != nil {
		t.Fatal(err)
	}
	select {
	case seq := <-ch:
		if seq != 42 {
			t.Fatalf("got %d, want 42 (the rolled-back 41 must not arrive)", seq)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	cancel()
	<-done
}
