package connector

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/a2a"
)

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connector.json")
	writeFile(t, path, `{
		"server": "http://agent-barcamp", "serverTokenFile": "/var/run/secrets/barcamp/token",
		"agentTokenFile": "/var/run/secrets/a2a/token",
		"participants": [{"name": "k8s", "endpoint": "http://agents:8083/agents/ns/k8s",
			"rooms": [{"kind": "repo", "key": "acme/api"}, {"kind": "general"}], "timeout": "5m"}]}`)
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Participants[0]
	if p.Protocol != a2a.V1 || !slices.Equal(p.Triggers, []string{TriggerMention}) || time.Duration(p.Timeout) != 5*time.Minute ||
		p.Concurrency != 2 || p.TurnsPerHour != 60 || p.ThreadTurns != 10 || p.MaxReplyChars != 8000 ||
		time.Duration(c.HeartbeatInterval) != time.Minute {
		t.Fatalf("defaults %+v %+v", c, p)
	}
	for name, bad := range map[string]string{
		"no participants": `{"server": "http://x", "serverTokenFile": "t", "participants": []}`,
		"bad server":      `{"server": "x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}]}]}`,
		"no token file":   `{"server": "http://x", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}]}]}`,
		"no rooms":        `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a"}]}`,
		"direct room":     `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "direct", "key": "x"}]}]}`,
		"bad trigger":     `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}], "triggers": ["all"]}]}`,
		"bad protocol":    `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}], "protocol": "2"}]}`,
		"bad duration":    `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}], "timeout": 5}]}`,
		"duplicate name":  `{"server": "http://x", "serverTokenFile": "t", "participants": [{"name": "a", "endpoint": "http://a", "rooms": [{"kind": "general"}]}, {"name": "a", "endpoint": "http://b", "rooms": [{"kind": "general"}]}]}`,
		"unknown field":   `{"server": "http://x", "serverTokenFile": "t", "agents": []}`,
	} {
		writeFile(t, path, bad)
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScanSecrets(t *testing.T) {
	for text, want := range map[string][]string{
		"the pod restarted twice":                          nil,
		"-----BEGIN RSA PRIVATE KEY-----\nMIIE":            {"private-key-block"},
		"key AKIAIOSFODNN7EXAMPLE":                         {"provider-token"},
		"glpat-abcdefghijklmnopqrstuv":                     {"provider-token"},
		"clone https://bot:hunter2hunter2@git.example.org": {"credentialed-url"},
		"password = correcthorsebattery":                   {"generic-password"},
	} {
		if got := scanSecrets(text); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

func TestMessageIDIsStableUUID(t *testing.T) {
	a, b := messageID("s", "m"), messageID("s", "m")
	if a != b || messageID("s", "n") == a || len(a) != 36 || a[14] != '5' {
		t.Fatalf("message ids %s %s", a, b)
	}
}
