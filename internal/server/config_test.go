package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseFlagsWithEnvFallback(t *testing.T) {
	env := map[string]string{
		"BARCAMP_DATABASE_URL":    "postgres://env",
		"BARCAMP_LISTEN":          ":1111",
		"BARCAMP_TASK_IDLE_CLOSE": "7d",
		"BARCAMP_DEV_AUTH":        "true",
	}
	var cfg Config
	fs := NewFlagSet(&cfg)
	if err := ParseFlags(fs, []string{"--listen", ":2222", "--repo-retention", "36h"}, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":2222" {
		t.Errorf("flag must win over env: %q", cfg.Listen)
	}
	if cfg.DatabaseURL != "postgres://env" || !cfg.DevAuth {
		t.Errorf("env fallback: %+v", cfg)
	}
	if cfg.TaskIdleClose != 7*24*time.Hour || cfg.RepoRetention != 36*time.Hour {
		t.Errorf("durations: %v %v", cfg.TaskIdleClose, cfg.RepoRetention)
	}
	if cfg.RoomLimit != 10 || cfg.DirectRetention != 30*24*time.Hour || cfg.TaskRetention != 30*24*time.Hour {
		t.Errorf("defaults: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid config refused: %v", err)
	}

	var bad Config
	err := ParseFlags(NewFlagSet(&bad), nil, func(k string) string {
		if k == "BARCAMP_TASK_RETENTION" {
			return "soon"
		}
		return ""
	})
	if err == nil {
		t.Error("invalid env value accepted")
	}
	if err := bad.Validate(); err == nil {
		t.Error("config without database URL and OIDC accepted")
	}
}

// A term shorter than it takes to count a session as silent would stop
// sessions that are only away for a moment.
func TestSessionSilentEndHasAFloor(t *testing.T) {
	cfg := testConfig()
	cfg.DatabaseURL = "postgres://x"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.SessionSilentEnd = time.Minute
	if err := cfg.Validate(); err == nil {
		t.Error("a term of a minute accepted")
	}
}

func TestDaysString(t *testing.T) {
	d := 14 * 24 * time.Hour
	if s := (days{&d}).String(); s != "14d" {
		t.Errorf("got %q", s)
	}
	d = 90 * time.Minute
	if s := (days{&d}).String(); s != "1h30m0s" {
		t.Errorf("got %q", s)
	}
}

func TestProviders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.json")
	if err := os.WriteFile(path, []byte(`{"rules":[{"groups":["devs"],"repos":["acme/*"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := ParseFlags(NewFlagSet(&cfg), []string{"--access-config", path}, func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.Providers(); err != nil {
		t.Fatalf("static and pattern: %v", err)
	}
	cfg.AccessProvider, cfg.GitLabURL, cfg.GitLabToken = "gitlab", "https://gitlab.example.org", "t"
	cfg.TaskProvider, cfg.JiraURL, cfg.JiraToken = "jira", "https://jira.example.org", "t"
	if _, _, err := cfg.Providers(); err != nil {
		t.Fatalf("gitlab and jira: %v", err)
	}
	cfg.AccessProvider = "ldap"
	if _, _, err := cfg.Providers(); err == nil {
		t.Error("unknown access provider accepted")
	}
	cfg.AccessProvider, cfg.TaskProvider = "gitlab", "linear"
	if _, _, err := cfg.Providers(); err == nil {
		t.Error("unknown task provider accepted")
	}
}

func TestMemoryConfig(t *testing.T) {
	var cfg Config
	env := map[string]string{"BARCAMP_DATABASE_URL": "postgres://x", "BARCAMP_DEV_AUTH": "true"}
	if err := ParseFlags(NewFlagSet(&cfg), nil, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	if cfg.TurnRetention != 90*24*time.Hour || cfg.SummaryRetention != 365*24*time.Hour || cfg.S3Threshold != 64<<10 {
		t.Fatalf("defaults %+v", cfg)
	}
	objects, scanner, sum, err := cfg.Memory()
	if err != nil || objects != nil || scanner != nil || sum != nil {
		t.Fatalf("memory features on by default: %v %v %v %v", objects, scanner, sum, err)
	}

	cfg.S3Endpoint, cfg.SummarizerURL = "http://localhost:9000", "https://llm.example.org/v1"
	if err := cfg.Validate(); err == nil {
		t.Fatal("endpoint without bucket and URL without model accepted")
	}
	cfg.S3Bucket, cfg.SummarizerModel, cfg.ScannerCommand = "b", "m", "trufflehog stdin --json"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	objects, scanner, sum, err = cfg.Memory()
	if err != nil || objects == nil || scanner == nil || sum == nil {
		t.Fatalf("memory features: %v %v %v %v", objects, scanner, sum, err)
	}
}
