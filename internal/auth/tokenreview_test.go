package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// fakeAPIServer is a Kubernetes API server that answers TokenReviews: a
// token "sa.<namespace>.<name>" authenticates as that service account for
// the audiences it was asked about, "user.x.y" as a person, anything else
// not at all.
type fakeAPIServer struct {
	ts      *httptest.Server
	caFile  string
	reviews atomic.Int32
	// lastAuth and lastAudiences are what the last review carried.
	lastAuth      atomic.Value
	lastAudiences atomic.Value
	// tokenAudiences, when set, are the audiences the tokens are valid for.
	tokenAudiences []string
	fail           atomic.Bool
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	f := &fakeAPIServer{}
	f.ts = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.ts.Close)
	f.caFile = filepath.Join(t.TempDir(), "ca.crt")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ts.Certificate().Raw})
	if err := os.WriteFile(f.caFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	f.reviews.Add(1)
	f.lastAuth.Store(r.Header.Get("Authorization"))
	if f.fail.Load() {
		http.Error(w, "etcd is down", http.StatusInternalServerError)
		return
	}
	var review tokenReview
	if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.Kind != "TokenReview" {
		http.Error(w, "bad review", http.StatusBadRequest)
		return
	}
	f.lastAudiences.Store(review.Spec.Audiences)
	valid := f.tokenAudiences
	if valid == nil {
		valid = []string{DefaultServiceAccountAudience}
	}
	var granted []string
	for _, a := range review.Spec.Audiences {
		if slices.Contains(valid, a) {
			granted = append(granted, a)
		}
	}
	parts := strings.Split(review.Spec.Token, ".")
	switch {
	case len(parts) == 3 && parts[0] == "sa" && len(granted) > 0:
		review.Status.Authenticated = true
		review.Status.User.Username = "system:serviceaccount:" + parts[1] + ":" + parts[2]
		review.Status.Audiences = granted
	case len(parts) == 3 && parts[0] == "user":
		review.Status.Authenticated = true
		review.Status.User.Username = "alice"
		review.Status.Audiences = granted
	default:
		review.Status.Error = "invalid bearer token"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(review)
}

func (f *fakeAPIServer) reviewer(t *testing.T, mod func(*TokenReviewConfig)) *TokenReview {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("server-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := TokenReviewConfig{
		APIServer: f.ts.URL,
		CAFile:    f.caFile,
		TokenFile: tokenFile,
		Services: []Service{{
			Namespace: "agents", ServiceAccount: "connector", Name: "cluster-agents", Team: "platform",
			Rooms:           []RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}, {Kind: api.RoomGeneral}},
			ReadTranscripts: true,
		}},
	}
	if mod != nil {
		mod(&cfg)
	}
	r, err := NewTokenReview(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTokenReviewMapsServiceAccount(t *testing.T) {
	f := newFakeAPIServer(t)
	r := f.reviewer(t, nil)
	id, err := r.Review(context.Background(), "sa.agents.connector")
	if err != nil {
		t.Fatal(err)
	}
	if id.Person != "team:platform" || id.DisplayName != "cluster-agents" || id.Service == nil {
		t.Fatalf("identity %+v", id)
	}
	if id.Service.Name != "cluster-agents" || !id.Service.ReadTranscripts {
		t.Errorf("service %+v", id.Service)
	}
	if !id.Service.ReadsRepository("acme/api") || id.Service.ReadsRepository("acme/web") || id.Service.ReadsTicket("acme/api") {
		t.Error("permissions do not follow the configuration")
	}
	if svc, ok := r.Service("cluster-agents"); !ok || !svc.ReadsRepository("acme/api") {
		t.Errorf("service by name %+v, %v", svc, ok)
	}
	if _, ok := r.Service("stranger"); ok {
		t.Error("found a service that is not configured")
	}
	if got := f.lastAuth.Load(); got != "Bearer server-token" {
		t.Errorf("review sent with %q, want the server's own token", got)
	}
	if got := f.lastAudiences.Load().([]string); !slices.Equal(got, []string{"agent-barcamp"}) {
		t.Errorf("review asked for audiences %v", got)
	}
}

func TestTokenReviewCachesPositiveAnswers(t *testing.T) {
	f := newFakeAPIServer(t)
	r := f.reviewer(t, nil)
	for range 3 {
		if _, err := r.Review(context.Background(), "sa.agents.connector"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.reviews.Load(); n != 1 {
		t.Errorf("%d reviews for one token, want 1", n)
	}
}

func TestTokenReviewRefusals(t *testing.T) {
	f := newFakeAPIServer(t)
	r := f.reviewer(t, nil)
	cases := map[string]struct {
		token string
		want  error
	}{
		"invalid token":           {"garbage.x.y", ErrUnauthenticated},
		"not a service account":   {"user.x.y", ErrUnauthenticated},
		"unknown service account": {"sa.agents.other", ErrServiceUnknown},
		"other namespace":         {"sa.default.connector", ErrServiceUnknown},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := r.Review(context.Background(), c.token)
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("%v does not count as unauthenticated", err)
			}
		})
	}
}

func TestTokenReviewAudience(t *testing.T) {
	f := newFakeAPIServer(t)
	f.tokenAudiences = []string{"kagent"}
	r := f.reviewer(t, nil)
	if _, err := r.Review(context.Background(), "sa.agents.connector"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a token for another audience: %v", err)
	}
	r = f.reviewer(t, func(c *TokenReviewConfig) { c.Audience = "kagent" })
	if _, err := r.Review(context.Background(), "sa.agents.connector"); err != nil {
		t.Fatalf("configured audience: %v", err)
	}
}

func TestTokenReviewAPIFailureIsNotAuthentication(t *testing.T) {
	f := newFakeAPIServer(t)
	f.fail.Store(true)
	r := f.reviewer(t, nil)
	_, err := r.Review(context.Background(), "sa.agents.connector")
	if err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("an unreachable API server must be an internal error, got %v", err)
	}
}

func TestTokenReviewRefusesUntrustedCertificate(t *testing.T) {
	f := newFakeAPIServer(t)
	// httptest servers share one certificate, so the other CA is made here
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	otherCA := filepath.Join(t.TempDir(), "other.crt")
	if err := os.WriteFile(otherCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	r := f.reviewer(t, func(c *TokenReviewConfig) { c.CAFile = otherCA })
	if _, err := r.Review(context.Background(), "sa.agents.connector"); err == nil {
		t.Fatal("reviewed against a server the CA does not vouch for")
	}
}

func TestLoadServices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.json")
	data := `{"services": [{"namespace": "agents", "serviceAccount": "connector", "name": "cluster-agents",
		"team": "platform", "rooms": [{"kind": "repo", "key": "acme/api"}, {"kind": "task", "key": "PROJ-1"}, {"kind": "general"}],
		"readTranscripts": true}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	services, err := LoadServices(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 1 || services[0].Name != "cluster-agents" || services[0].Rooms != nil ||
		!slices.Equal(services[0].Repositories, []string{"acme/api"}) || !slices.Equal(services[0].Tickets, []string{"PROJ-1"}) {
		t.Fatalf("services %+v", services)
	}
	// both spellings are merged without duplicates
	data = `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t",
		"repositories": ["acme/web", "acme/api"], "tickets": ["PROJ-1"],
		"rooms": [{"kind": "repo", "key": "acme/api"}, {"kind": "task", "key": "PROJ-2"}]}]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if services, err = LoadServices(path); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(services[0].Repositories, []string{"acme/web", "acme/api"}) ||
		!slices.Equal(services[0].Tickets, []string{"PROJ-1", "PROJ-2"}) {
		t.Fatalf("merged %+v", services)
	}
	for name, bad := range map[string]string{
		"missing team":      `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c"}]}`,
		"direct room":       `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t", "rooms": [{"kind": "direct", "key": "x"}]}]}`,
		"repo without key":  `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t", "rooms": [{"kind": "repo"}]}]}`,
		"empty ticket":      `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t", "tickets": [""]}]}`,
		"duplicate account": `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t"}, {"namespace": "a", "serviceAccount": "b", "name": "d", "team": "t"}]}`,
		"duplicate name":    `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t"}, {"namespace": "a", "serviceAccount": "x", "name": "c", "team": "t"}]}`,
		"unknown field":     `{"services": [{"namespace": "a", "serviceAccount": "b", "name": "c", "team": "t", "room": []}]}`,
	} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadServices(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
