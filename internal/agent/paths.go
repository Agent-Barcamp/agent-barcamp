// Package agent is the workstation helper: one background process per user
// and machine that keeps the event stream to the server, delivers peer
// messages into Claude Code and Codex sessions, and serves the helper API
// (docs/api.md) on a Unix socket.
package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// Paths are the files the helper uses.
type Paths struct {
	// Socket is the helper API's Unix socket.
	Socket string
	// State holds the lock file, the event cursor, the delivery journal and
	// the log.
	State string
	// Config holds one credential file per server.
	Config string
}

// DefaultPaths returns the paths docs/api.md names for this OS;
// AGENT_BARCAMP_SOCKET overrides the socket.
func DefaultPaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return Paths{}, err
	}
	var socketDir, state string
	switch runtime.GOOS {
	case "darwin":
		socketDir = filepath.Join(home, "Library", "Application Support", "agent-barcamp")
		state = socketDir
	default:
		state = filepath.Join(home, ".local", "state", "agent-barcamp")
		if v := os.Getenv("XDG_STATE_HOME"); v != "" && filepath.IsAbs(v) {
			state = filepath.Join(v, "agent-barcamp")
		}
		socketDir = state
		if v := os.Getenv("XDG_RUNTIME_DIR"); v != "" && filepath.IsAbs(v) {
			socketDir = filepath.Join(v, "agent-barcamp")
		}
	}
	socket := filepath.Join(socketDir, "agent.sock")
	if v := os.Getenv("AGENT_BARCAMP_SOCKET"); v != "" {
		socket = v
	}
	return Paths{
		Socket: socket,
		State:  state,
		Config: filepath.Join(cfg, "agent-barcamp"),
	}, nil
}

// writePrivate writes data to path through a temporary file, mode 0600.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// errNotEnrolled means no credential is stored for any server.
var errNotEnrolled = errors.New("this workstation is not enrolled; run agent-barcamp enrol --server <url> --name <machine>")
