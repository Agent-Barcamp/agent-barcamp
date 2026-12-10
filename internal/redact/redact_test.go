package redact

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The secrets below are generated per run; none is real.

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func randomString(t *testing.T, alphabet string, n int) string {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			t.Fatal(err)
		}
		b[i] = alphabet[k.Int64()]
	}
	return string(b)
}

func newRedactor(t *testing.T, o Options) *Redactor {
	t.Helper()
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func pemKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestPEMKeySplitAcrossEntries(t *testing.T) {
	r := newRedactor(t, Options{})
	key := pemKey(t)
	lines := strings.Split(strings.TrimSpace(key), "\n")
	half := len(lines) / 2
	parts := []string{
		"Tool result: here is the key\n" + strings.Join(lines[:half], "\n"),
		strings.Join(lines[half:], "\n") + "\nend of output",
		"unrelated prose stays",
	}
	out, counts := r.Redact(parts)
	for _, l := range lines[1 : len(lines)-1] {
		for i, o := range out {
			if strings.Contains(o, l) {
				t.Fatalf("part %d still holds key material: %q", i, o)
			}
		}
	}
	if !strings.HasPrefix(out[0], "Tool result: here is the key\n[redacted:") || !strings.HasSuffix(out[1], "]\nend of output") {
		t.Fatalf("out = %q", out[:2])
	}
	if out[2] != "unrelated prose stays" || counts[2] != nil {
		t.Fatalf("third part = %q %v", out[2], counts[2])
	}
	if len(counts[0]) != 1 || len(counts[1]) != 1 {
		t.Fatalf("counts = %v", counts)
	}
}

func TestPEMKeyCutOff(t *testing.T) {
	r := newRedactor(t, Options{})
	key := pemKey(t)
	cut := key[:len(key)/2]
	out, counts := r.Redact([]string{"cat id_rsa\n" + cut + "\n[truncated: 800 of 1600 bytes kept]"})
	if strings.Contains(out[0], "MII") || counts[0]["private-key-block"] != 1 {
		t.Fatalf("out = %q, counts %v", out[0], counts)
	}
}

func TestTokensInToolResults(t *testing.T) {
	r := newRedactor(t, Options{})
	gh := "ghp_" + randomString(t, alnum, 36)
	slack := "xoxb-" + randomString(t, "0123456789", 12) + "-" + randomString(t, "0123456789", 13) + "-" + randomString(t, alnum, 24)
	password := randomString(t, alnum, 14)
	url := "postgres://app:" + password + "@db.example.org:5432/app"
	blob := randomString(t, alnum+"+_", 40)
	parts := []string{
		"Tool call Bash: {\"command\":\"env\"}",
		"Tool result: GITHUB_TOKEN=" + gh + "\nSLACK=" + slack + "\nDATABASE_URL=" + url + "\nSEED=" + blob,
		"assistant: I used " + gh + " again",
	}
	out, counts := r.Redact(parts)
	for _, secret := range []string{gh, slack, password, blob} {
		for i, o := range out {
			if strings.Contains(o, secret) {
				t.Fatalf("part %d leaks %q: %q", i, secret[:6], o)
			}
		}
	}
	if !strings.Contains(out[1], "postgres://app:[redacted:credentialed-url]@db.example.org:5432/app") {
		t.Fatalf("url = %q", out[1])
	}
	if out[0] != parts[0] {
		t.Fatalf("clean part changed: %q", out[0])
	}
	if !strings.Contains(out[2], "I used [redacted:") {
		t.Fatalf("repeated secret = %q", out[2])
	}
	total := 0
	for _, n := range counts[1] {
		total += n
	}
	if total < 4 {
		t.Fatalf("counts = %v", counts[1])
	}
	for rule := range counts[1] {
		if strings.Contains(rule, gh) || strings.Contains(rule, password) {
			t.Fatal("a rule name carries the secret")
		}
	}
}

func TestOrdinaryTextStays(t *testing.T) {
	r := newRedactor(t, Options{})
	parts := []string{
		"Commit 3f2a9c1d8e7b6a5f4e3d2c1b0a9f8e7d6c5b4a39 fixed the bug in /home/alice/src/acme-api/internal/auth/session_store.go",
		"Session 0f8fad5b-d9cb-469f-a165-70867728950e ended; see https://example.org/docs/how-to-configure-the-helper",
		"func TestMemoryEndpointsAndSearch(t *testing.T) { return }",
	}
	out, counts := r.Redact(parts)
	for i := range parts {
		if out[i] != parts[i] || counts[i] != nil {
			t.Fatalf("part %d changed: %q %v", i, out[i], counts[i])
		}
	}
}

func TestExtraRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.toml")
	rules := `
[[rules]]
id = "acme-internal-token"
description = "ACME internal token"
regex = '''acme_[0-9a-f]{32}'''
keywords = ["acme_"]
`
	if err := os.WriteFile(path, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRedactor(t, Options{ExtraRules: path})
	tok := "acme_" + randomString(t, "0123456789abcdef", 32)
	out, counts := r.Redact([]string{"export ACME=" + tok})
	if strings.Contains(out[0], tok) || counts[0]["acme-internal-token"] != 1 {
		t.Fatalf("out = %q counts = %v", out[0], counts)
	}
	if _, err := New(Options{ExtraRules: filepath.Join(dir, "missing.toml")}); err == nil {
		t.Fatal("a missing rule file must fail")
	}
}
