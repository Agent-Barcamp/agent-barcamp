package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// ErrServiceUnknown means a valid service-account token whose service
// account no configured service names. It counts as unauthenticated.
var ErrServiceUnknown = fmt.Errorf("%w: service_unknown", ErrUnauthenticated)

// DefaultServiceAccountAudience is the audience projected tokens for the
// server carry unless configured otherwise.
const DefaultServiceAccountAudience = "agent-barcamp"

// TeamPrefix starts the owner of everything an in-cluster agent writes: its
// service's team, "team:<team>". No person's subject starts with it.
const TeamPrefix = "team:"

// Default paths of an in-cluster pod's service-account credentials.
const (
	inClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	inClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
)

// RoomRef names a repository or ticket as files before 0.19.0 do, as the
// room of kind and key; the general room of those files names nothing.
type RoomRef struct {
	Kind api.RoomKind `json:"kind"`
	Key  string       `json:"key,omitempty"`
}

// FoldRooms adds what rooms name to repositories and tickets, and drops
// names given twice.
func FoldRooms(rooms []RoomRef, repositories, tickets []string) ([]string, []string, error) {
	for _, r := range rooms {
		switch {
		case r.Kind == api.RoomGeneral:
		case r.Kind != api.RoomRepo && r.Kind != api.RoomTask:
			return nil, nil, fmt.Errorf("rooms are repo, task or general, not %q", r.Kind)
		case r.Key == "":
			return nil, nil, fmt.Errorf("a %s room needs a key", r.Kind)
		case r.Kind == api.RoomRepo:
			repositories = append(repositories, r.Key)
		default:
			tickets = append(tickets, r.Key)
		}
	}
	repositories, tickets = unique(repositories), unique(tickets)
	if slices.Contains(repositories, "") || slices.Contains(tickets, "") {
		return nil, nil, errors.New("repositories and tickets must not be empty")
	}
	return repositories, tickets, nil
}

// unique drops repeated names, keeping the order of their first appearance.
func unique(names []string) []string {
	var out []string
	for _, n := range names {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// Service is an in-cluster agent's identity: the service account it runs
// as, the service name it acts under, the team that owns what it writes, the
// repositories and tickets it may read and whether it may read transcripts,
// whole or only their prose.
type Service struct {
	Namespace      string   `json:"namespace"`
	ServiceAccount string   `json:"serviceAccount"`
	Name           string   `json:"name"`
	Team           string   `json:"team"`
	Repositories   []string `json:"repositories,omitempty"`
	Tickets        []string `json:"tickets,omitempty"`
	// Rooms is read from files written before 0.19.0 and folded into
	// Repositories and Tickets on load.
	Rooms           []RoomRef `json:"rooms,omitempty"`
	ReadTranscripts bool      `json:"readTranscripts"`
	// ProseOnly limits the turns the service reads and searches to what
	// people and agents wrote, without tool calls and their output.
	ProseOnly bool `json:"proseOnly"`
}

// OnlyProse reports whether the caller reads turns without their tool calls
// and output. A nil service, a person, reads whole turns.
func (s *Service) OnlyProse() bool { return s != nil && s.ProseOnly }

// ReadsRepository reports whether the service may read a repository. A nil
// service reads none.
func (s *Service) ReadsRepository(repo string) bool {
	return s != nil && slices.Contains(s.Repositories, repo)
}

// ReadsTicket reports whether the service may read a ticket. A nil service
// reads none.
func (s *Service) ReadsTicket(key string) bool {
	return s != nil && slices.Contains(s.Tickets, key)
}

// ServicesFile is the file that configures in-cluster agents' services.
type ServicesFile struct {
	Services []Service `json:"services"`
}

// LoadServices reads and checks a services file.
func LoadServices(path string) ([]Service, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f ServicesFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := checkServices(f.Services); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f.Services, nil
}

func checkServices(services []Service) error {
	accounts, names := map[string]bool{}, map[string]bool{}
	for i, s := range services {
		if s.Namespace == "" || s.ServiceAccount == "" || s.Name == "" || s.Team == "" {
			return fmt.Errorf("service %d: namespace, serviceAccount, name and team are required", i)
		}
		account := s.Namespace + "/" + s.ServiceAccount
		if accounts[account] {
			return fmt.Errorf("service account %s is listed twice", account)
		}
		if names[s.Name] {
			return fmt.Errorf("service name %s is listed twice", s.Name)
		}
		accounts[account], names[s.Name] = true, true
		repositories, tickets, err := FoldRooms(s.Rooms, s.Repositories, s.Tickets)
		if err != nil {
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
		services[i].Repositories, services[i].Tickets, services[i].Rooms = repositories, tickets, nil
	}
	return nil
}

// TokenReviewConfig configures TokenReview authentication.
type TokenReviewConfig struct {
	// APIServer is the Kubernetes API's base URL; empty uses the in-cluster
	// address from KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT.
	APIServer string
	// CAFile verifies the API server; empty uses the pod's service-account CA.
	CAFile string
	// TokenFile holds the server's own token for the TokenReview call, read
	// on every call because the kubelet rotates it; empty uses the pod's
	// service-account token.
	TokenFile string
	// Audience must be among the reviewed token's audiences; default
	// DefaultServiceAccountAudience.
	Audience string
	Services []Service
	// CacheTTL is how long a positive answer is remembered; default 1 minute.
	CacheTTL time.Duration
}

// TokenReview checks projected service-account tokens with the Kubernetes
// TokenReview API and maps their service accounts to configured services.
// It speaks plain HTTPS to the API server instead of using client-go, which
// would add a large dependency tree for one POST.
type TokenReview struct {
	cfg      TokenReviewConfig
	http     *http.Client
	services map[string]Service

	mu    sync.Mutex
	cache map[[32]byte]cached
}

type cached struct {
	id      Identity
	expires time.Time
}

// maxCached bounds the answer cache; it is cleared when full.
const maxCached = 1024

// NewTokenReview returns a reviewer. It fails when the API server's address
// or CA cannot be determined.
func NewTokenReview(cfg TokenReviewConfig) (*TokenReview, error) {
	if cfg.APIServer == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("not running in a cluster: set the Kubernetes API server address")
		}
		cfg.APIServer = "https://" + net.JoinHostPort(host, port)
	}
	cfg.APIServer = strings.TrimRight(cfg.APIServer, "/")
	if cfg.CAFile == "" {
		cfg.CAFile = inClusterCAFile
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = inClusterTokenFile
	}
	if cfg.Audience == "" {
		cfg.Audience = DefaultServiceAccountAudience
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = time.Minute
	}
	if err := checkServices(cfg.Services); err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("kubernetes CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("kubernetes CA %s holds no certificate", cfg.CAFile)
	}
	services := map[string]Service{}
	for _, s := range cfg.Services {
		services[s.Namespace+"/"+s.ServiceAccount] = s
	}
	return &TokenReview{
		cfg: cfg,
		http: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
		services: services,
		cache:    map[[32]byte]cached{},
	}, nil
}

// tokenReview is the authentication.k8s.io/v1 TokenReview object, as far as
// it is used here.
type tokenReview struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Token     string   `json:"token"`
		Audiences []string `json:"audiences,omitempty"`
	} `json:"spec"`
	Status struct {
		Authenticated bool `json:"authenticated"`
		User          struct {
			Username string `json:"username"`
		} `json:"user"`
		Audiences []string `json:"audiences,omitempty"`
		Error     string   `json:"error,omitempty"`
	} `json:"status"`
}

// Service implements ServiceAccountReviewer.
func (r *TokenReview) Service(name string) (Service, bool) {
	for _, svc := range r.services {
		if svc.Name == name {
			return svc, true
		}
	}
	return Service{}, false
}

// Review implements ServiceAccountReviewer.
func (r *TokenReview) Review(ctx context.Context, token string) (Identity, error) {
	key := sha256.Sum256([]byte(token))
	now := time.Now()
	r.mu.Lock()
	if c, ok := r.cache[key]; ok && now.Before(c.expires) {
		r.mu.Unlock()
		return c.id, nil
	}
	r.mu.Unlock()

	username, err := r.review(ctx, token)
	if err != nil {
		return Identity{}, err
	}
	rest, ok := strings.CutPrefix(username, "system:serviceaccount:")
	if !ok {
		return Identity{}, fmt.Errorf("%w: %s is not a service account", ErrUnauthenticated, username)
	}
	ns, name, _ := strings.Cut(rest, ":")
	svc, ok := r.services[ns+"/"+name]
	if !ok {
		return Identity{}, fmt.Errorf("%w: no service is configured for %s/%s", ErrServiceUnknown, ns, name)
	}
	id := Identity{Person: TeamPrefix + svc.Team, DisplayName: svc.Name, Service: &svc}

	r.mu.Lock()
	if len(r.cache) >= maxCached {
		clear(r.cache)
	}
	r.cache[key] = cached{id: id, expires: now.Add(r.cfg.CacheTTL)}
	r.mu.Unlock()
	return id, nil
}

// review asks the API server about a token and returns its username.
func (r *TokenReview) review(ctx context.Context, token string) (string, error) {
	own, err := os.ReadFile(r.cfg.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read own service-account token: %w", err)
	}
	var req tokenReview
	req.APIVersion, req.Kind = "authentication.k8s.io/v1", "TokenReview"
	req.Spec.Token, req.Spec.Audiences = token, []string{r.cfg.Audience}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		r.cfg.APIServer+"/apis/authentication.k8s.io/v1/tokenreviews", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(own)))
	resp, err := r.http.Do(hreq)
	if err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token review: API server answered %d: %.200s", resp.StatusCode, data)
	}
	var res tokenReview
	if err := json.Unmarshal(data, &res); err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	if !res.Status.Authenticated {
		return "", fmt.Errorf("%w: token review: %s", ErrUnauthenticated, res.Status.Error)
	}
	if !slices.Contains(res.Status.Audiences, r.cfg.Audience) {
		return "", fmt.Errorf("%w: token is not for audience %s", ErrUnauthenticated, r.cfg.Audience)
	}
	return res.Status.User.Username, nil
}
