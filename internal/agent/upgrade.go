package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Version is this binary's release. The helper reports it in its status,
// and EnsureRunning replaces a helper of an older release with this one;
// main sets it from the build.
var Version = "dev"

// HandOver stops the helper for a caller of release version when the
// helper's own release is older, so that the caller's binary takes over;
// it reports whether the helper stops. The state on disk carries the
// sessions, the queue and the journal over to the next helper.
func (a *Agent) HandOver(version string) bool {
	if !olderVersion(a.cfg.Version, version) {
		return false
	}
	a.log.Printf("handing over to release %s", version)
	a.mu.Lock()
	stop := a.stop
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
	return true
}

// olderVersion reports whether a helper of release running should make way
// for release own. A helper without a release version (one from before
// versioned helpers, or a local build) is older than any release; a caller
// without a release version never replaces a helper.
func olderVersion(running, own string) bool {
	o, opre, ok := parseVersion(own)
	if !ok {
		return false
	}
	r, rpre, ok := parseVersion(running)
	if !ok {
		return true
	}
	for i := range r {
		if r[i] != o[i] {
			return r[i] < o[i]
		}
	}
	switch {
	case rpre == opre, rpre == "":
		return false
	case opre == "":
		return true
	default:
		return rpre < opre
	}
}

// parseVersion reads a semantic version, with or without a leading v.
func parseVersion(v string) (nums [3]int, pre string, ok bool) {
	v = strings.TrimPrefix(v, "v")
	v, _, _ = strings.Cut(v, "+")
	core, pre, _ := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return nums, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strings.HasPrefix(p, "+") {
			return nums, "", false
		}
		nums[i] = n
	}
	return nums, pre, true
}

// ensureOptions configure ensureRunning.
type ensureOptions struct {
	// version is the caller's release.
	version string
	// wait bounds the wait for a started helper to answer.
	wait time.Duration
	// handover is the extra time an older helper gets to stop; default 5 s.
	handover time.Duration
	// start starts a helper; the channel closes when it exits, as it does
	// at once when another helper holds the lock.
	start func() (<-chan struct{}, error)
}

// ensureRunning returns a client of a helper whose release is not older
// than the caller's. An older helper is asked to hand over (POST
// /v1/shutdown), or, from before that route, sent SIGTERM; then the
// caller's helper starts. A newer helper is left alone. The helper's lock
// keeps concurrent callers from running two helpers: a second one exits.
func ensureRunning(ctx context.Context, paths Paths, o ensureOptions) (*Local, error) {
	if o.handover <= 0 {
		o.handover = 5 * time.Second
	}
	l := Dial(paths.Socket)
	deadline := time.Now().Add(o.wait)
	var started <-chan struct{} // the helper this call started, until it exits
	askedOld := false
	for {
		st, err := l.status(ctx)
		answers := err == nil
		switch {
		case answers && !olderVersion(st.Version, o.version):
			return l, nil
		case answers && !askedOld:
			askedOld = true
			deadline = time.Now().Add(o.wait + o.handover)
			if err := l.handOver(ctx, o.version); err != nil && l.Alive(ctx) {
				// it stays: an older helper serves better than none
				return l, nil
			}
		case !answers && started == nil:
			if started, err = o.start(); err != nil {
				return nil, err
			}
		}
		if time.Now().After(deadline) {
			if answers {
				return l, nil // the older helper did not stop in time and still serves
			}
			return nil, fmt.Errorf("the helper did not start within %s; see %s", o.wait, filepath.Join(paths.State, "agent.log"))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		select {
		case <-started:
			// it found the lock taken, by the older helper still stopping
			// or by a concurrent caller's helper
			started = nil
		default:
		}
	}
}

// status reads the helper's status, briefly.
func (l *Local) status(ctx context.Context) (HelperStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var st HelperStatus
	err := l.Do(ctx, http.MethodGet, "/v1/status", nil, &st)
	return st, err
}

// handOver asks the helper to stop for release version, and sends SIGTERM
// to a helper without the shutdown route.
func (l *Local) handOver(ctx context.Context, version string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := l.Do(ctx, http.MethodPost, "/v1/shutdown", api.HelperShutdownRequest{Version: version}, nil)
	var le *LocalError
	if err == nil || !errors.As(err, &le) || (le.Status != http.StatusNotFound && le.Status != http.StatusMethodNotAllowed) {
		return err
	}
	return terminateHelper(l.Socket)
}

// terminateHelper sends SIGTERM to the process serving socket, only when it
// is an agent-barcamp binary.
func terminateHelper(socket string) error {
	pid, err := socketPeerPID(socket)
	if err != nil {
		return err
	}
	if pid <= 0 || pid == os.Getpid() || CommandName(pid) != "agent-barcamp" {
		return fmt.Errorf("process %d serving %s is not an agent-barcamp helper", pid, socket)
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}

// socketPeerPID returns the process that listens on the Unix socket.
func socketPeerPID(socket string) (int, error) {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var perr error
	if err := raw.Control(func(fd uintptr) { pid, perr = peerPID(int(fd)) }); err != nil {
		return 0, err
	}
	return pid, perr
}
