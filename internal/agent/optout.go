package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// The person can switch Agent Barcamp off, or its session memory, on this
// workstation (the keys "enabled": false and "memory": "off" of
// settingsFile) and for their account (the server's preferences). Either
// one off wins.

// OptOut is what is switched off for the sessions of this workstation.
type OptOut struct {
	// Off: no hooks, no rooms, no chat, no memory.
	Off bool `json:"off,omitempty"`
	// MemoryOff: every session starts private; /barcamp private off
	// resumes capture for that session only.
	MemoryOff bool `json:"memory_off,omitempty"`
}

// Preferences are the person's switches on the server; empty fields read
// as on.
type Preferences = api.Preferences

// preferencesPath is the server API of the person's preferences.
const preferencesPath = "/api/v1/me/preferences"

// errBarcampOff refuses a session while Agent Barcamp is switched off.
var errBarcampOff = errors.New("Agent Barcamp is off on this workstation or for your account; /barcamp on (or agent-barcamp on) turns it on")

// LocalOptOut reads the workstation's own switches from configDir.
func LocalOptOut(configDir string) OptOut {
	var keys struct {
		Enabled *bool  `json:"enabled"`
		Memory  string `json:"memory"`
	}
	data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
	if err != nil || json.Unmarshal(data, &keys) != nil {
		return OptOut{}
	}
	return OptOut{Off: keys.Enabled != nil && !*keys.Enabled, MemoryOff: keys.Memory == "off"}
}

// With adds the person's server preferences: either one off wins.
func (o OptOut) With(p Preferences) OptOut {
	return OptOut{Off: o.Off || p.Chat == "off", MemoryOff: o.MemoryOff || p.Memory == "off"}
}

// SetLocalOptOut writes the workstation's switches into settingsFile and
// leaves every other key as it is; nil leaves a switch alone. Switching
// one back on removes its key, so the file holds only what was switched
// off.
func SetLocalOptOut(configDir string, enabled, memory *bool) error {
	path := filepath.Join(configDir, settingsFile)
	raw := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if enabled != nil {
		delete(raw, "enabled")
		if !*enabled {
			raw["enabled"] = json.RawMessage("false")
		}
	}
	if memory != nil {
		delete(raw, "memory")
		if !*memory {
			raw["memory"] = json.RawMessage(`"off"`)
		}
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// GetPreferences reads the person's preferences; a server without them
// has everything on.
func GetPreferences(ctx context.Context, c *client.Client) (Preferences, error) {
	var p Preferences
	err := c.Do(ctx, http.MethodGet, preferencesPath, nil, &p, nil)
	if client.StatusOf(err) == http.StatusNotFound {
		return Preferences{}, nil
	}
	return p, err
}

// PutPreferences changes the person's preferences; empty fields stay.
func PutPreferences(ctx context.Context, c *client.Client, p Preferences) error {
	return c.Do(ctx, http.MethodPut, preferencesPath, p, nil, nil)
}

// optOutLocked is what is switched off now: the workstation's switches and
// the preferences the helper read last.
func (a *Agent) optOutLocked() OptOut {
	return LocalOptOut(a.cfg.Paths.Config).With(a.prefs)
}

// refreshPreferences reads the person's preferences from the server.
func (a *Agent) refreshPreferences(ctx context.Context, c *client.Client) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := GetPreferences(ctx, c)
	if err != nil {
		a.log.Printf("reading the preferences: %v", err)
		return
	}
	a.mu.Lock()
	a.prefs = p
	a.mu.Unlock()
}

// HelperStatus is GET /v1/status: the status object, what is switched
// off and the helper's release.
type HelperStatus struct {
	api.Status
	OptOut OptOut `json:"opt_out"`
	// Version is the helper's release; helpers before it report none.
	Version string `json:"version,omitempty"`
}
