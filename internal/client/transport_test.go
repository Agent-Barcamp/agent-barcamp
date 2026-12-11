package client

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// freezer hands out connections it can silence all at once: a frozen
// connection reads nothing and swallows what is written, as a connection
// whose peer vanished behind a VPN or a NAT does.
type freezer struct {
	net.Listener
	mu    sync.Mutex
	conns []*freezable
}

func (f *freezer) Accept() (net.Conn, error) {
	c, err := f.Listener.Accept()
	if err != nil {
		return nil, err
	}
	fc := &freezable{Conn: c, closed: make(chan struct{})}
	f.mu.Lock()
	f.conns = append(f.conns, fc)
	f.mu.Unlock()
	return fc, nil
}

func (f *freezer) freeze() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.mu.Lock()
		c.frozen = true
		c.mu.Unlock()
	}
}

type freezable struct {
	net.Conn
	mu     sync.Mutex
	frozen bool
	once   sync.Once
	closed chan struct{}
}

func (c *freezable) isFrozen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frozen
}

func (c *freezable) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.isFrozen() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *freezable) Write(b []byte) (int, error) {
	if c.isFrozen() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func (c *freezable) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A silently dead HTTP/2 connection is dropped after the health check, and
// requests go through a new one; without the check every request was
// multiplexed onto the dead connection until TCP gave up, which a live
// helper showed as minutes of failing heartbeats.
func TestTransportDropsDeadHTTP2Connection(t *testing.T) {
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ts.EnableHTTP2 = true
	l := &freezer{Listener: ts.Listener}
	ts.Listener = l
	ts.StartTLS()
	defer ts.Close()

	tr := newTransport(200*time.Millisecond, 200*time.Millisecond)
	tr.TLSClientConfig = ts.Client().Transport.(*http.Transport).TLSClientConfig
	client := &http.Client{Transport: tr}
	get := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Fatalf("protocol %s, want HTTP/2", resp.Proto)
		}
		return nil
	}
	if err := get(); err != nil {
		t.Fatal(err)
	}
	l.freeze()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := get()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still failing on the dead connection: %v", err)
		}
	}
}
