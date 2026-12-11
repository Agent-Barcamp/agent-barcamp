package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Credential is a workstation's enrolment with one server, stored at
// <config>/<server host>.json with mode 0600.
type Credential struct {
	Server        string `json:"server"`
	WorkstationID string `json:"workstation_id"`
	Name          string `json:"name"`
	Credential    string `json:"credential"`
}

// CredentialPath returns where the credential for server is stored.
func CredentialPath(configDir, server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("not a server URL: %q", server)
	}
	host := strings.NewReplacer(":", "_", "/", "_").Replace(u.Host)
	return filepath.Join(configDir, host+".json"), nil
}

// SaveCredential stores c.
func SaveCredential(configDir string, c Credential) (string, error) {
	path, err := CredentialPath(configDir, c.Server)
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	return path, writePrivate(path, append(data, '\n'))
}

// credentialFiles lists the stored credential files, sorted.
func credentialFiles(configDir string) []string {
	matches, _ := filepath.Glob(filepath.Join(configDir, "*.json"))
	files := matches[:0]
	for _, m := range matches {
		if filepath.Base(m) != settingsFile {
			files = append(files, m)
		}
	}
	sort.Strings(files)
	return files
}

// LoadCredential reads the credential of server, or, when server is empty,
// the only credential stored.
func LoadCredential(configDir, server string) (Credential, error) {
	var path string
	if server != "" {
		p, err := CredentialPath(configDir, server)
		if err != nil {
			return Credential{}, err
		}
		path = p
	} else {
		matches := credentialFiles(configDir)
		switch len(matches) {
		case 0:
			return Credential{}, errNotEnrolled
		case 1:
			path = matches[0]
		default:
			return Credential{}, fmt.Errorf("enrolled with %d servers; set AGENT_BARCAMP_SERVER to choose one", len(matches))
		}
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Credential{}, errNotEnrolled
	}
	if err != nil {
		return Credential{}, err
	}
	var c Credential
	if err := json.Unmarshal(data, &c); err != nil {
		return Credential{}, fmt.Errorf("%s: %w", path, err)
	}
	if c.Server == "" || c.Credential == "" {
		return Credential{}, fmt.Errorf("%s holds no credential", path)
	}
	return c, nil
}
