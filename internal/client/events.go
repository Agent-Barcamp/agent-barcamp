package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// StreamOptions configures Stream.
type StreamOptions struct {
	// LastEventID is the cursor to resume after; 0 starts fresh.
	LastEventID int64
	// OnEvent handles one event. The cursor advances past the event only when
	// it returns nil; an error drops the connection and resumes before it.
	OnEvent func(api.Event) error
	// OnResync runs after the server answered 410 cursor_expired; the stream
	// then starts over without a cursor. The caller reads again what it follows.
	OnResync func()
	// OnConnected reports connection changes: true once a stream is open,
	// false when it dropped.
	OnConnected func(bool)
	// MinBackoff and MaxBackoff bound the reconnect delay, which doubles
	// after each failure and resets after a stream that delivered something.
	MinBackoff, MaxBackoff time.Duration
	// KeepAlive is how long the stream may stay silent before it counts as
	// dead. The server sends a comment every 15 seconds; default 45 s.
	KeepAlive time.Duration
}

// ErrCursorExpired is the 410 answer to a cursor older than the replay window.
var ErrCursorExpired = errors.New("event cursor expired")

// Stream follows GET /api/v1/events until ctx ends, reconnecting with
// backoff and resuming with Last-Event-ID. It returns ctx's error, or the
// error of a 401 or 403, which retrying cannot fix.
func (c *Client) Stream(ctx context.Context, opts StreamOptions) error {
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = time.Second
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = 60 * time.Second
		if opts.MaxBackoff < opts.MinBackoff {
			opts.MaxBackoff = opts.MinBackoff
		}
	}
	if opts.KeepAlive <= 0 {
		opts.KeepAlive = 45 * time.Second
	}
	connected := func(v bool) {
		if opts.OnConnected != nil {
			opts.OnConnected(v)
		}
	}
	cursor := opts.LastEventID
	backoff := opts.MinBackoff
	for {
		progressed, err := c.streamOnce(ctx, &cursor, opts, connected)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case errors.Is(err, ErrCursorExpired):
			cursor = 0
			if opts.OnResync != nil {
				opts.OnResync()
			}
			backoff = opts.MinBackoff
			continue
		case StatusOf(err) == http.StatusUnauthorized || StatusOf(err) == http.StatusForbidden:
			return err
		}
		if progressed {
			backoff = opts.MinBackoff
		}
		// full jitter keeps a fleet of helpers from reconnecting in step
		wait := backoff/2 + rand.N(backoff/2+1)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff *= 2
		if backoff > opts.MaxBackoff {
			backoff = opts.MaxBackoff
		}
	}
}

// streamOnce runs one connection; progressed reports whether it delivered
// at least one event.
func (c *Client) streamOnce(ctx context.Context, cursor *int64, opts StreamOptions, connected func(bool)) (progressed bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/events", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if *cursor > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(*cursor, 10))
	}
	// the stream must not inherit an overall request timeout
	httpClient := &http.Client{Transport: c.http().Transport}
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return false, ErrCursorExpired
	}
	if resp.StatusCode != http.StatusOK {
		return false, decodeError(resp)
	}
	connected(true)
	defer connected(false)

	// the watchdog cancels the request when the stream stays silent
	var mu sync.Mutex
	last := time.Now()
	touch := func() { mu.Lock(); last = time.Now(); mu.Unlock() }
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	go func() {
		tick := time.NewTicker(opts.KeepAlive / 4)
		defer tick.Stop()
		for {
			select {
			case <-watchdogDone:
				return
			case <-tick.C:
				mu.Lock()
				silent := time.Since(last)
				mu.Unlock()
				if silent > opts.KeepAlive {
					cancel()
					return
				}
			}
		}
	}()

	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	var id, typ string
	var data strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if ctx.Err() != nil {
				return progressed, fmt.Errorf("event stream silent for %s", opts.KeepAlive)
			}
			return progressed, err
		}
		touch()
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if data.Len() > 0 {
				ev, perr := parseEvent(id, typ, data.String())
				if perr == nil && opts.OnEvent != nil {
					if herr := opts.OnEvent(ev); herr != nil {
						return progressed, herr
					}
				}
				if ev.Seq > *cursor {
					*cursor = ev.Seq
				}
				progressed = true
			}
			id, typ = "", ""
			data.Reset()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // keep-alive comment
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "event":
			typ = value
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		}
	}
}

func parseEvent(id, typ, data string) (api.Event, error) {
	var ev api.Event
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return ev, err
	}
	if ev.Seq == 0 && id != "" {
		ev.Seq, _ = strconv.ParseInt(id, 10, 64)
	}
	if ev.Type == "" {
		ev.Type = api.EventType(typ)
	}
	return ev, nil
}
