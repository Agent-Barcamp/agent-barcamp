package scan

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// fakeScanner writes a shell script that reports a finding for every line
// containing FAKE-SECRET, reading the file argument or standard input, and
// exits with code.
func fakeScanner(t *testing.T, code string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-scanner")
	script := `#!/bin/sh
echo "scanner log line" >&2
if [ -n "$1" ]; then input="$1"; else input=-; fi
grep FAKE-SECRET "$input" | while read -r _; do echo '{"DetectorName":"Fake","Raw":"x"}'; done
echo 'not json'
exit ` + code + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCommandStdinAndFile(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, args string }{{"stdin", ""}, {"file", " {file}"}} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewCommand(fakeScanner(t, "0")+tc.args, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.Scan(ctx, "a\nFAKE-SECRET here\nb FAKE-SECRET\n")
			if err != nil || len(got) != 2 || !slices.Equal(Rules(got), []string{"Fake"}) {
				t.Fatalf("findings %+v %v", got, err)
			}
			if got, err := c.Scan(ctx, "clean"); err != nil || len(got) != 0 {
				t.Fatalf("clean %+v %v", got, err)
			}
		})
	}
}

func TestCommandExitCodes(t *testing.T) {
	ctx := context.Background()
	c, _ := NewCommand(fakeScanner(t, "183"), time.Second*10)
	if got, err := c.Scan(ctx, "FAKE-SECRET"); err != nil || len(got) != 1 {
		t.Fatalf("exit 183: %+v %v", got, err)
	}
	c, _ = NewCommand(fakeScanner(t, "2"), time.Second*10)
	if _, err := c.Scan(ctx, "x"); err == nil {
		t.Fatal("exit 2 is not an error")
	}
	if _, err := NewCommand("  ", 0); err == nil {
		t.Fatal("empty command accepted")
	}
}

// TestTruffleHog runs the real scanner when BARCAMP_TEST_TRUFFLEHOG names
// its binary.
func TestTruffleHog(t *testing.T) {
	bin := os.Getenv("BARCAMP_TEST_TRUFFLEHOG")
	if bin == "" {
		t.Skip("BARCAMP_TEST_TRUFFLEHOG is not set")
	}
	c, err := NewCommand(bin+" stdin --no-verification --no-update --json", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// AWS's documented example key pair.
	got, err := c.Scan(context.Background(), "user: deploy with AKIAYVP4CIPPERUVIFXG and wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	if err != nil || !slices.Contains(Rules(got), "AWS") {
		t.Fatalf("findings %+v %v", got, err)
	}
}

func TestParseFindings(t *testing.T) {
	got := parseFindings([]byte(`{"RuleID":"aws-key"}
{"rule":"x"}
{}
[1]
`))
	if !slices.Equal(Rules(got), []string{"aws-key", "unknown", "x"}) || len(got) != 3 {
		t.Fatalf("%+v", got)
	}
}

func TestParseFindingLocations(t *testing.T) {
	got := parseFindings([]byte(`{"RuleID":"aws-key","Secret":"AKIAEXAMPLE","Match":"key=AKIAEXAMPLE","StartLine":3}
{"DetectorName":"Github","Raw":"ghp_example","SourceMetadata":{"Data":{"Stdin":{"line":7}}}}
{"rule":"x"}
`))
	want := []Finding{{Rule: "aws-key", Secret: "AKIAEXAMPLE", Line: 3}, {Rule: "Github", Secret: "ghp_example", Line: 7}, {Rule: "x"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
