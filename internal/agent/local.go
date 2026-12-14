package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Local is a client of the helper API on the helper's Unix socket.
type Local struct {
	Socket string
	http   *http.Client
}

// Dial returns a client for the helper listening on socket.
func Dial(socket string) *Local {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &Local{Socket: socket, http: &http.Client{Transport: transport}}
}

// LocalError is a non-2xx answer of the helper.
type LocalError struct {
	Status int
	Body   api.Error
}

func (e *LocalError) Error() string {
	return fmt.Sprintf("helper answered %d %s: %s", e.Status, e.Body.Code, e.Body.Message)
}

// Do sends one request to the helper and decodes a JSON answer into out.
func (l *Local) Do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent-barcamp"+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		e := &LocalError{Status: resp.StatusCode}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e.Body)
		return e
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Alive reports whether the helper answers.
func (l *Local) Alive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return l.Do(ctx, http.MethodGet, "/v1/status", nil, nil) == nil
}

// EnsureRunning returns a client of a helper of this release or a newer
// one: it starts `<exe> agent` detached when the socket does not answer,
// first stopping a helper of an older release, and waits up to wait for
// it.
func EnsureRunning(ctx context.Context, paths Paths, exe string, wait time.Duration) (*Local, error) {
	return ensureRunning(ctx, paths, ensureOptions{version: Version, wait: wait, start: func() (<-chan struct{}, error) {
		return spawnHelper(paths, exe)
	}})
}

// spawnHelper starts `<exe> agent` detached, logging to agent.log; the
// channel closes when it exits.
func spawnHelper(paths Paths, exe string) (<-chan struct{}, error) {
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(paths.State, 0o700); err != nil {
		return nil, err
	}
	logFile, err := os.OpenFile(filepath.Join(paths.State, "agent.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd := exec.Command(exe, "agent")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// the helper outlives the harness, so it must not hold the harness's
	// inbox token in its environment longer than needed
	cmd.Env = withoutEnv(os.Environ(), "CLAUDE_CODE_MESSAGING_TOKEN")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	return exited, nil
}

func withoutEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, kv := range env {
		drop := false
		for _, n := range names {
			if len(kv) > len(n) && kv[:len(n)+1] == n+"=" {
				drop = true
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}
