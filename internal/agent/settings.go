package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// settingsFile is the workstation's settings in the config directory, which
// an organization's plugin or a provisioning tool writes to point the
// workstation at its server.
const settingsFile = "config.json"

// settings is what settingsFile holds.
type settings struct {
	// Server is the default server URL.
	Server string `json:"server"`
}

// DefaultServer returns the server URL to use when no --server flag names
// one: AGENT_BARCAMP_SERVER, else the server of config.json in configDir,
// else "".
func DefaultServer(configDir string, getenv func(string) string) string {
	if v := getenv("AGENT_BARCAMP_SERVER"); v != "" {
		return v
	}
	data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
	if err != nil {
		return ""
	}
	var s settings
	if json.Unmarshal(data, &s) != nil {
		return ""
	}
	return s.Server
}
