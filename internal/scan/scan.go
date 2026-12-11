// Package scan re-scans uploaded transcript turns for secrets on the
// server, with an engine independent of the workstation's redaction.
package scan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Finding is one secret a scanner found. Secret and Line say where, as
// far as the scanner tells: the server uses them to locate the finding and
// never stores or shows Secret.
type Finding struct {
	Rule string
	// Secret is the matched text (TruffleHog's Raw, Gitleaks' Secret or
	// Match, or a secret field), if the scanner reports it.
	Secret string
	// Line is the line of the scanned text it was found on, from 1, or 0.
	Line int
}

// Scanner scans the text of a turn.
type Scanner interface {
	Scan(ctx context.Context, text string) ([]Finding, error)
}

// FilePlaceholder in a command's arguments is replaced by the path of a
// temporary file holding the text; without it the text goes to standard
// input.
const FilePlaceholder = "{file}"

// Command runs an external scanner per turn, such as
// "trufflehog stdin --no-verification --no-update --json". It
// reads JSON objects, one per line, from standard output: every object is
// a finding, named by its DetectorName (TruffleHog), RuleID (Gitleaks) or
// rule field. Exit codes 0 and 183 (TruffleHog's --fail on findings) are
// success; others are errors.
type Command struct {
	args    []string
	timeout time.Duration
	// TempDir holds the temporary files; empty uses os.TempDir.
	TempDir string
}

// NewCommand parses a command line split at white space.
func NewCommand(command string, timeout time.Duration) (*Command, error) {
	args := strings.Fields(command)
	if len(args) == 0 {
		return nil, errors.New("empty scanner command")
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &Command{args: args, timeout: timeout}, nil
}

// Scan implements Scanner.
func (c *Command) Scan(ctx context.Context, text string) ([]Finding, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	args := slices.Clone(c.args)
	var stdin *strings.Reader
	if slices.Contains(args, FilePlaceholder) {
		dir, err := os.MkdirTemp(c.TempDir, "barcamp-scan-")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		path := dir + "/turn.txt"
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			return nil, err
		}
		for j := range args {
			if args[j] == FilePlaceholder {
				args[j] = path
			}
		}
	} else {
		stdin = strings.NewReader(text)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 183) {
		msg := stderr.String()
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return nil, fmt.Errorf("scanner: %w: %s", err, strings.TrimSpace(msg))
	}
	return parseFindings(stdout.Bytes()), nil
}

func parseFindings(out []byte) []Finding {
	var findings []Finding
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		rule := "unknown"
		for _, k := range []string{"DetectorName", "RuleID", "rule"} {
			if v, ok := obj[k].(string); ok && v != "" {
				rule = v
				break
			}
		}
		f := Finding{Rule: rule, Line: findingLine(obj)}
		for _, k := range []string{"Raw", "Secret", "Match", "secret"} {
			if v, ok := obj[k].(string); ok && v != "" {
				f.Secret = v
				break
			}
		}
		findings = append(findings, f)
	}
	return findings
}

// findingLine returns the line of a finding: Gitleaks' StartLine, a line
// field, or the line of TruffleHog's source metadata (SourceMetadata.Data.
// <source>.line).
func findingLine(obj map[string]any) int {
	for _, k := range []string{"StartLine", "line"} {
		if v, ok := obj[k].(float64); ok && v > 0 {
			return int(v)
		}
	}
	meta, _ := obj["SourceMetadata"].(map[string]any)
	data, _ := meta["Data"].(map[string]any)
	for _, src := range data {
		if m, ok := src.(map[string]any); ok {
			if v, ok := m["line"].(float64); ok && v > 0 {
				return int(v)
			}
		}
	}
	return 0
}

// Rules returns the distinct rules of findings, sorted.
func Rules(findings []Finding) []string {
	var out []string
	for _, f := range findings {
		if !slices.Contains(out, f.Rule) {
			out = append(out, f.Rule)
		}
	}
	slices.Sort(out)
	return out
}
