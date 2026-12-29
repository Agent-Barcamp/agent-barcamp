package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// settingsFile is the workstation's settings in the config directory, which
// an organization's plugin or a provisioning tool writes to point the
// workstation at its server and to configure its sessions' attributes
// (docs/session-attributes.md).
const settingsFile = "config.json"

// Local sources: only the workstation's own configuration may use them,
// never the server's.
const (
	// sourceEnv is the value of the environment variable Var of the
	// helper.
	sourceEnv api.SourceType = "env"
	// sourceGitConfig is the git configuration value Key in the session's
	// directory.
	sourceGitConfig api.SourceType = "git_config"
	// sourceCommand is the output of Command run in the session's
	// directory.
	sourceCommand api.SourceType = "command"
)

func localSourceType(t api.SourceType) bool {
	return t == sourceEnv || t == sourceGitConfig || t == sourceCommand
}

// Limits of command sources.
const (
	defaultCommandTimeout = 2 * time.Second
	maxCommandTimeout     = 10 * time.Second
	maxCommandOutput      = 4 << 10 // bytes read of a command's output
)

// Forges a change_request attribute can ask, through their command-line
// tools.
const (
	forgeGitHub = "github" // gh
	forgeGitLab = "gitlab" // glab
)

// settings is what settingsFile holds.
type settings struct {
	// Server is the default server URL.
	Server     string             `json:"server"`
	Repository repositorySettings `json:"repository"`
	// Forge turns on change_request attributes.
	Forge string `json:"forge,omitempty"`
	// Attributes, when set, take precedence over the server's declarations
	// of the same names; see mergeConfig.
	Attributes []localAttribute `json:"attributes,omitempty"`
	// Rooms is checked and ignored: helpers before 0.18.0 joined by it.
	Rooms api.RoomConfig `json:"rooms"`
}

// repositorySettings says how the repository is read from the session's
// directory: the path of the Git remote Remote (default origin, else the
// first remote), rewritten by Pattern and Replace when Pattern matches.
type repositorySettings struct {
	Remote  string `json:"remote,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Replace string `json:"replace,omitempty"`
}

// localAttribute is an attribute declaration of the workstation, whose
// source may also be local.
type localAttribute struct {
	api.AttributeSpec
	Source localSource `json:"source"`
}

// localSource is a built-in derivation or a local source.
type localSource struct {
	api.AttributeSource
	// Var is the environment variable of sourceEnv.
	Var string `json:"var,omitempty"`
	// Key is the git configuration key of sourceGitConfig.
	Key string `json:"key,omitempty"`
	// Command and Timeout (default 2s, at most 10s) are sourceCommand's.
	Command []string `json:"command,omitempty"`
	Timeout string   `json:"timeout,omitempty"`
}

// timeout returns the command timeout.
func (s localSource) timeout() time.Duration {
	if d, err := time.ParseDuration(s.Timeout); err == nil && d > 0 {
		return d
	}
	return defaultCommandTimeout
}

func (s settings) validate() error {
	specs := make([]api.AttributeSpec, len(s.Attributes))
	var errs []error
	for i, a := range s.Attributes {
		specs[i] = a.AttributeSpec
		specs[i].Source = a.Source.AttributeSource
		if a.Disabled {
			continue
		}
		switch a.Source.Type {
		case sourceEnv:
			if a.Source.Var == "" {
				errs = append(errs, fmt.Errorf("attribute %q: env needs var", a.Name))
			}
		case sourceGitConfig:
			if a.Source.Key == "" {
				errs = append(errs, fmt.Errorf("attribute %q: git_config needs key", a.Name))
			}
		case sourceCommand:
			if len(a.Source.Command) == 0 || a.Source.Command[0] == "" {
				errs = append(errs, fmt.Errorf("attribute %q: command needs command", a.Name))
			}
			if a.Source.Timeout != "" {
				if d, err := time.ParseDuration(a.Source.Timeout); err != nil || d <= 0 || d > maxCommandTimeout {
					errs = append(errs, fmt.Errorf("attribute %q: timeout must be a duration up to %v", a.Name, maxCommandTimeout))
				}
			}
		}
	}
	errs = append(errs, api.ValidateSessionConfig(specs, s.Rooms, localSourceType))
	switch s.Forge {
	case "", forgeGitHub, forgeGitLab:
	default:
		errs = append(errs, fmt.Errorf("forge %q: use github or gitlab", s.Forge))
	}
	if _, err := regexp.Compile(s.Repository.Pattern); err != nil {
		errs = append(errs, fmt.Errorf("repository pattern: %w", err))
	}
	return errors.Join(errs...)
}

// loadSettings reads settingsFile in configDir; a missing file gives the
// zero settings. Unknown keys are ignored, so that a newer plugin's
// settings do not break an older helper.
func loadSettings(configDir string) (settings, error) {
	var s settings
	data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return settings{}, fmt.Errorf("%s: %w", settingsFile, err)
	}
	if err := s.validate(); err != nil {
		return settings{Server: s.Server}, fmt.Errorf("%s: %w", settingsFile, err)
	}
	return s, nil
}

// DefaultServer returns the server URL to use when no --server flag names
// one: AGENT_BARCAMP_SERVER, else the server of config.json in configDir,
// else "".
func DefaultServer(configDir string, getenv func(string) string) string {
	if v := getenv("AGENT_BARCAMP_SERVER"); v != "" {
		return v
	}
	s, _ := loadSettings(configDir)
	return s.Server
}
