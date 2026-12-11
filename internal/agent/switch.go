package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// Switches the person can flip with `agent-barcamp off|on` and
// `agent-barcamp private always|default` (and /barcamp in Claude Code).
const (
	SwitchOff           = "off"
	SwitchOn            = "on"
	SwitchMemoryAlways  = "private-always"
	SwitchMemoryDefault = "private-default"
)

// SwitchOptions configures Switch; zero values take the process's own.
type SwitchOptions struct {
	Paths Paths
	// Exe starts the helper after `on`; empty starts none.
	Exe    string
	Out    io.Writer
	Getenv func(string) string
}

// Switch flips one of the person's switches: on this workstation (its
// settings), for the person's account when the workstation is enrolled
// (the server's preferences), and in a running helper.
func Switch(ctx context.Context, which string, o SwitchOptions) error {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	t, f := true, false
	var enabled, memory *bool
	var prefs Preferences
	switch which {
	case SwitchOff:
		enabled, prefs = &f, Preferences{Chat: "off"}
	case SwitchOn:
		enabled, prefs = &t, Preferences{Chat: "on"}
	case SwitchMemoryAlways:
		memory, prefs = &f, Preferences{Memory: "off"}
	case SwitchMemoryDefault:
		memory, prefs = &t, Preferences{Memory: "on"}
	default:
		return fmt.Errorf("unknown switch %q", which)
	}
	if err := SetLocalOptOut(o.Paths.Config, enabled, memory); err != nil {
		return err
	}
	account := ""
	if cred, err := LoadCredential(o.Paths.Config, DefaultServer(o.Paths.Config, o.Getenv)); err == nil {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := PutPreferences(pctx, client.New(cred.Server, cred.Credential), prefs)
		cancel()
		switch {
		case err == nil:
			account = " and for your account"
		case client.StatusOf(err) == http.StatusNotFound:
			account = " (your server keeps no account switches yet, so only here)"
		default:
			account = fmt.Sprintf(" (for your account it could not be changed: %v)", err)
		}
	}
	local := Dial(o.Paths.Socket)
	if which == SwitchOn && o.Exe != "" {
		// the session this was typed in joins its rooms through the helper
		if l, err := EnsureRunning(ctx, o.Paths, o.Exe, 2*time.Second); err == nil {
			local = l
		}
	}
	if local.Alive(ctx) {
		_ = local.Do(ctx, http.MethodPost, "/v1/preferences/refresh", nil, nil)
	}
	_, err := fmt.Fprintln(o.Out, switchMessage(which, account))
	return err
}

func switchMessage(which, account string) string {
	switch which {
	case SwitchOff:
		return "Agent Barcamp is off on this workstation" + account + ": sessions join no rooms, get no messages and keep no memory. " +
			"/barcamp on (agent-barcamp on) turns it back on."
	case SwitchOn:
		return "Agent Barcamp is on again on this workstation" + account + ". Sessions join their rooms; an open one joins in a moment."
	case SwitchMemoryAlways:
		return "Session memory is off for every new session on this workstation" + account + ". " +
			"/barcamp private off resumes it for one session; /barcamp private default turns it back on."
	default:
		return "New sessions keep their memory again on this workstation" + account + ". Sessions that are private stay private until /barcamp private off."
	}
}
