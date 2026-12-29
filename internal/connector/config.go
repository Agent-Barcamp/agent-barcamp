package connector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/a2a"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
)

// Triggers that start an agent's turn.
const (
	// TriggerMention starts a turn for every wake delivery: a mention of the
	// agent's session, a question or answer addressed to it, a direct message.
	TriggerMention = "mention"
	// TriggerQuestion starts a turn for every new question (not a reply in a
	// thread) that wakes it. It declares that the participant works on its
	// repositories and tickets, so that questions about them reach it while
	// nobody claims them.
	TriggerQuestion = "question"
)

// Config is the connector's configuration file.
type Config struct {
	// Server is the Agent Barcamp server's base URL.
	Server string `json:"server"`
	// ServerTokenFile holds the projected service-account token for the
	// server, read on every request because the kubelet rotates it.
	ServerTokenFile string `json:"serverTokenFile"`
	// AgentTokenFile holds the projected service-account token sent to the
	// agents' A2A endpoints, read on every call; empty sends none.
	AgentTokenFile string        `json:"agentTokenFile,omitempty"`
	Participants   []Participant `json:"participants"`
	// HeartbeatInterval is how often sessions report their state; default
	// and at most 60 s, as the server counts a silent session offline.
	HeartbeatInterval Duration `json:"heartbeatInterval,omitempty"`
}

// Participant is one A2A agent taking part in Agent Barcamp.
type Participant struct {
	// Name is the agent's name; it is its session's harness session id, so
	// the session survives restarts.
	Name string `json:"name"`
	// Endpoint is the agent's A2A JSON-RPC URL.
	Endpoint string `json:"endpoint"`
	// Protocol is the A2A version the agent speaks: "1.0" (default) or "0.3".
	Protocol a2a.Protocol `json:"protocol,omitempty"`
	// Repositories and Tickets are what the participant answers questions
	// about; the server's configuration of the service must allow them.
	Repositories []string `json:"repositories,omitempty"`
	Tickets      []string `json:"tickets,omitempty"`
	// Rooms is read from files written before 0.19.0 and folded into
	// Repositories and Tickets.
	Rooms []auth.RoomRef `json:"rooms,omitempty"`
	// Triggers start turns: "mention" (default) and "question".
	Triggers []string `json:"triggers,omitempty"`
	// Timeout bounds one turn; default 10 minutes.
	Timeout Duration `json:"timeout,omitempty"`
	// Concurrency is how many turns run at once; default 2.
	Concurrency int `json:"concurrency,omitempty"`
	// TurnsPerHour bounds the turns started in any hour; default 60.
	TurnsPerHour int `json:"turnsPerHour,omitempty"`
	// ThreadTurns bounds the turns in one thread, the hop limit of an
	// exchange; default 10.
	ThreadTurns int `json:"threadTurns,omitempty"`
	// MaxReplyChars cuts longer replies; default 8000.
	MaxReplyChars int `json:"maxReplyChars,omitempty"`
	// PollInterval is how often a running task is read; default 2 s.
	PollInterval Duration `json:"pollInterval,omitempty"`
}

// Duration is a time.Duration written as a string such as "10m".
type Duration time.Duration

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string such as \"10m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("negative duration %q", s)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// LoadConfig reads, checks and completes a configuration file.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.complete(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// complete checks the configuration and fills in defaults.
func (c *Config) complete() error {
	var errs []error
	if u, err := url.Parse(c.Server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, errors.New("server must be an http or https URL"))
	}
	if c.ServerTokenFile == "" {
		errs = append(errs, errors.New("serverTokenFile is required"))
	}
	if len(c.Participants) == 0 {
		errs = append(errs, errors.New("at least one participant is required"))
	}
	if c.HeartbeatInterval == 0 || c.HeartbeatInterval > Duration(time.Minute) {
		c.HeartbeatInterval = Duration(time.Minute)
	}
	names := map[string]bool{}
	for i := range c.Participants {
		p := &c.Participants[i]
		if p.Name == "" || names[p.Name] {
			errs = append(errs, fmt.Errorf("participant %d: name missing or used twice", i))
		}
		names[p.Name] = true
		if u, err := url.Parse(p.Endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("participant %s: endpoint must be an http or https URL", p.Name))
		}
		switch p.Protocol {
		case "":
			p.Protocol = a2a.V1
		case a2a.V1, a2a.V03:
		default:
			errs = append(errs, fmt.Errorf("participant %s: protocol must be 1.0 or 0.3", p.Name))
		}
		// an old file may name the general room alone, which folds into nothing
		if len(p.Repositories)+len(p.Tickets)+len(p.Rooms) == 0 {
			errs = append(errs, fmt.Errorf("participant %s: at least one repository or ticket is required", p.Name))
		}
		repositories, tickets, err := auth.FoldRooms(p.Rooms, p.Repositories, p.Tickets)
		if err != nil {
			errs = append(errs, fmt.Errorf("participant %s: %w", p.Name, err))
		}
		p.Repositories, p.Tickets, p.Rooms = repositories, tickets, nil
		if len(p.Triggers) == 0 {
			p.Triggers = []string{TriggerMention}
		}
		for _, t := range p.Triggers {
			if t != TriggerMention && t != TriggerQuestion {
				errs = append(errs, fmt.Errorf("participant %s: unknown trigger %q", p.Name, t))
			}
		}
		setDefault(&p.Timeout, Duration(10*time.Minute))
		setDefault(&p.Concurrency, 2)
		setDefault(&p.TurnsPerHour, 60)
		setDefault(&p.ThreadTurns, 10)
		setDefault(&p.MaxReplyChars, 8000)
		setDefault(&p.PollInterval, Duration(2*time.Second))
		if p.Concurrency < 0 || p.TurnsPerHour < 0 || p.ThreadTurns < 0 || p.MaxReplyChars < 0 {
			errs = append(errs, fmt.Errorf("participant %s: limits must be positive", p.Name))
		}
	}
	return errors.Join(errs...)
}

func setDefault[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

func (p *Participant) triggers(t string) bool { return slices.Contains(p.Triggers, t) }

// scopes are what the participant answers questions about.
func (p *Participant) scopes() []api.Scope {
	var out []api.Scope
	for _, repo := range p.Repositories {
		out = append(out, api.Scope{Kind: api.ScopeRepo, Repo: repo})
	}
	for _, key := range p.Tickets {
		out = append(out, api.Scope{Kind: api.ScopeTicket, Key: key})
	}
	return out
}
