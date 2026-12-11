// Package fanout announces committed events to every server replica, so each
// replica can push them to its own event-stream subscribers.
package fanout

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Fanout publishes event sequence numbers inside the transaction that
// commits the event, and hands every replica's subscribers a signal for each.
// A signal only says "new events may exist"; subscribers read the events
// from the database, so a lost or merged signal costs latency, not events.
type Fanout interface {
	// Publish announces seq when tx commits.
	Publish(ctx context.Context, tx pgx.Tx, seq int64) error
	// Subscribe returns a channel of signals and a function that ends the
	// subscription.
	Subscribe() (<-chan int64, func())
	// Run receives announcements until ctx ends.
	Run(ctx context.Context) error
	// Ready is closed once announcements are received.
	Ready() <-chan struct{}
}

// Hub hands signals to local subscribers.
type Hub struct {
	mu   sync.Mutex
	subs map[chan int64]struct{}
}

// Subscribe implements Fanout.
func (h *Hub) Subscribe() (<-chan int64, func()) {
	ch := make(chan int64, 16)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[chan int64]struct{}{}
	}
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// Broadcast signals every subscriber without blocking. A subscriber whose
// buffer is full has signals pending already, so dropping one loses nothing.
func (h *Hub) Broadcast(seq int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- seq:
		default:
		}
	}
}

// Channel is the PostgreSQL notification channel.
const Channel = "barcamp_events"

// Postgres is a Fanout over PostgreSQL LISTEN/NOTIFY.
type Postgres struct {
	Hub
	pool      *pgxpool.Pool
	log       *slog.Logger
	readyOnce sync.Once
	ready     chan struct{}
}

// NewPostgres returns a LISTEN/NOTIFY fan-out on the pool's database.
func NewPostgres(pool *pgxpool.Pool, log *slog.Logger) *Postgres {
	return &Postgres{pool: pool, log: log, ready: make(chan struct{})}
}

// Publish implements Fanout with pg_notify, which PostgreSQL delivers on
// commit only.
func (p *Postgres) Publish(ctx context.Context, tx pgx.Tx, seq int64) error {
	_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", Channel, strconv.FormatInt(seq, 10))
	return err
}

// Ready implements Fanout.
func (p *Postgres) Ready() <-chan struct{} { return p.ready }

// Run implements Fanout. It holds one connection that listens, and
// reconnects with backoff. After a reconnect it signals subscribers with 0,
// because announcements may have been missed meanwhile. The connection is
// taken from the pool, and closing the pool waits for it, so end ctx and
// wait for Run to return before closing the pool.
func (p *Postgres) Run(ctx context.Context) error {
	backoff := 100 * time.Millisecond
	first := true
	for {
		err := p.listen(ctx, !first)
		if ctx.Err() != nil {
			return nil
		}
		first = false
		p.log.Warn("event listener lost its connection", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Second)
	}
}

func (p *Postgres) listen(ctx context.Context, resync bool) error {
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{Channel}.Sanitize()); err != nil {
		return err
	}
	p.readyOnce.Do(func() { close(p.ready) })
	if resync {
		p.Broadcast(0)
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			// The connection's state is unknown; do not return it to the pool.
			_ = conn.Hijack().Close(context.Background())
			return err
		}
		seq, err := strconv.ParseInt(n.Payload, 10, 64)
		if err != nil {
			p.log.Warn("ignoring malformed event notification", "payload", n.Payload)
			continue
		}
		p.Broadcast(seq)
	}
}
