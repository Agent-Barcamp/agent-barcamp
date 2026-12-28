package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/blob"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/summary"
)

// Config is the server's configuration.
type Config struct {
	Listen        string
	MetricsListen string
	DatabaseURL   string
	// Migrate applies database migrations on start.
	Migrate bool

	// DevAuth accepts "dev:<person>" bearer tokens. Never in production.
	DevAuth bool
	// OIDC verifies the access tokens presented at enrolment.
	OIDCIssuer      string
	OIDCAudience    string
	OIDCPersonClaim string
	OIDCGroupsClaim string
	OIDCNameClaim   string
	// OIDCClientID and OIDCScopes are what helpers use to obtain enrolment
	// tokens, served at GET /api/v1/config.
	OIDCClientID string
	OIDCScopes   string

	// ServicesConfig is the JSON file of in-cluster agents' services; empty
	// refuses service-account tokens.
	ServicesConfig string
	// ServiceAccountAudience must be among a service-account token's
	// audiences.
	ServiceAccountAudience string
	// KubernetesAPI is the API server that reviews service-account tokens;
	// empty uses the in-cluster address.
	KubernetesAPI string

	// SessionConfig is the JSON file of the organization's session
	// attributes and room rules that helpers fetch; empty publishes none.
	SessionConfig string

	OperatorsGroup string
	AdminsGroup    string
	GeneralRoom    string
	RoomLimit      int

	// ScopeKinds names, comma-separated, the scope kinds the server takes;
	// empty takes all. ResponsibilityMaxTerm ends every responsibility at
	// the latest.
	ScopeKinds            string
	ResponsibilityMaxTerm time.Duration

	// SessionSilentEnd ends a session not heard from for this long.
	SessionSilentEnd   time.Duration
	TaskIdleClose      time.Duration
	TaskRetention      time.Duration
	RepoRetention      time.Duration
	DirectRetention    time.Duration
	TombstoneRetention time.Duration
	// MaintenanceInterval is how often retention, partitioning and task
	// closing run.
	MaintenanceInterval time.Duration

	AccessProvider       string
	AccessConfig         string
	GitLabURL            string
	GitLabToken          string
	GitLabMinAccessLevel int
	AccessCacheTTL       time.Duration

	TaskProvider   string
	TaskKeyPattern string
	JiraURL        string
	JiraUser       string
	JiraToken      string

	// Session memory.
	TurnRetention      time.Duration
	SummaryRetention   time.Duration
	AccessLogRetention time.Duration
	// SearchTrigram adds a trigram index to search where PostgreSQL has
	// the pg_trgm extension or lets the server create it.
	SearchTrigram bool
	// MaxTurnSize limits an upload's body in bytes.
	MaxTurnSize int

	// Object storage for turn bodies of at least S3Threshold bytes; without
	// an endpoint every body stays in PostgreSQL.
	S3Endpoint  string
	S3Bucket    string
	S3Region    string
	S3AccessKey string
	S3SecretKey string
	S3Insecure  bool
	S3Threshold int

	// ScannerCommand re-scans uploaded turns; empty turns the re-scan off.
	ScannerCommand string
	ScannerTimeout time.Duration

	// SummarizerURL is an OpenAI-compatible API base URL; empty turns
	// summaries off.
	SummarizerURL         string
	SummarizerModel       string
	SummarizerAPIKey      string
	SummarizerDailyTokens int64
	SummarizerMaxInput    int
	SummaryDelay          time.Duration
	// Web configures the web UI's sign-in and the refresh of groups.
	Web WebConfig
}

// EnvPrefix starts the environment variable that stands in for each flag:
// --database-url falls back to BARCAMP_DATABASE_URL.
const EnvPrefix = "BARCAMP_"

// EnvName returns the environment variable of a flag.
func EnvName(flagName string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// days is a duration flag that also accepts whole days, such as "14d".
type days struct{ d *time.Duration }

func (v days) String() string {
	if v.d == nil {
		return ""
	}
	if *v.d%(24*time.Hour) == 0 && *v.d != 0 {
		return strconv.FormatInt(int64(*v.d/(24*time.Hour)), 10) + "d"
	}
	return v.d.String()
}

func (v days) Set(s string) error {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		i, err := strconv.Atoi(n)
		if err != nil || i < 0 {
			return fmt.Errorf("invalid number of days %q", s)
		}
		*v.d = time.Duration(i) * 24 * time.Hour
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*v.d = d
	return nil
}

// NewFlagSet returns the flags of "agent-barcamp server" bound to cfg, with
// defaults filled in.
func NewFlagSet(cfg *Config) *flag.FlagSet {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.StringVar(&cfg.Listen, "listen", ":8080", "address of the API")
	fs.StringVar(&cfg.MetricsListen, "metrics-listen", ":9090", "address of the Prometheus metrics endpoint")
	fs.StringVar(&cfg.DatabaseURL, "database-url", "", "PostgreSQL URL")
	fs.BoolVar(&cfg.Migrate, "migrate", true, "apply database migrations on start")

	fs.BoolVar(&cfg.DevAuth, "dev-auth", false, "accept dev:<person> bearer tokens (development only)")
	fs.StringVar(&cfg.OIDCIssuer, "oidc-issuer", "", "OIDC issuer whose access tokens enrol workstations")
	fs.StringVar(&cfg.OIDCAudience, "oidc-audience", "", "audience required in enrolment access tokens; empty skips the check")
	fs.StringVar(&cfg.OIDCPersonClaim, "oidc-person-claim", "sub", "token claim that identifies the person")
	fs.StringVar(&cfg.OIDCGroupsClaim, "oidc-groups-claim", "groups", "token claim that lists the person's groups")
	fs.StringVar(&cfg.OIDCNameClaim, "oidc-name-claim", "name", "token claim with the person's display name")
	fs.StringVar(&cfg.OIDCClientID, "oidc-client-id", "", "public OIDC client helpers sign in with (authorization code with PKCE)")
	fs.StringVar(&cfg.OIDCScopes, "oidc-scopes", "openid profile", "space-separated scopes helpers request at sign-in")

	fs.StringVar(&cfg.ServicesConfig, "services-config", "", "JSON file mapping in-cluster agents' service accounts to services; empty refuses them")
	fs.StringVar(&cfg.ServiceAccountAudience, "service-account-audience", auth.DefaultServiceAccountAudience, "audience in-cluster agents' projected tokens must carry")
	fs.StringVar(&cfg.KubernetesAPI, "kubernetes-api", "", "Kubernetes API server for TokenReview; empty uses the in-cluster address")

	fs.StringVar(&cfg.SessionConfig, "session-config", "", "JSON file of the session attributes and room rules published to helpers; empty publishes none")
	fs.StringVar(&cfg.OperatorsGroup, "operators-group", "", "group that reads every task room and the general room")
	fs.StringVar(&cfg.AdminsGroup, "admins-group", "", "group that may delete anything and revoke any workstation")
	fs.StringVar(&cfg.GeneralRoom, "general-room", "general", "name of the general room")
	fs.IntVar(&cfg.RoomLimit, "room-limit", 10, "repo and task rooms a session may join")

	fs.StringVar(&cfg.ScopeKinds, "scope-kinds", "", "comma-separated scope kinds of responsibilities and messages; empty takes all of path, ticket, branch, merge_request, alert, incident and repo")
	cfg.ResponsibilityMaxTerm = defaultMaxTerm
	fs.Var(days{&cfg.ResponsibilityMaxTerm}, "responsibility-max-term", "end every responsibility after this long at the latest")

	cfg.SessionSilentEnd = 24 * time.Hour
	cfg.TaskIdleClose = 14 * 24 * time.Hour
	cfg.TaskRetention = 30 * 24 * time.Hour
	cfg.RepoRetention = 90 * 24 * time.Hour
	cfg.DirectRetention = 30 * 24 * time.Hour
	cfg.TombstoneRetention = 365 * 24 * time.Hour
	cfg.MaintenanceInterval = 10 * time.Minute
	fs.Var(days{&cfg.SessionSilentEnd}, "session-silent-end", "end a session not heard from for this long, until it is heard from again")
	fs.Var(days{&cfg.TaskIdleClose}, "task-idle-close", "close a task room after this long without a post")
	fs.Var(days{&cfg.TaskRetention}, "task-retention", "keep messages of a task room this long after it closes")
	fs.Var(days{&cfg.RepoRetention}, "repo-retention", "keep messages of repo rooms and the general room this long")
	fs.Var(days{&cfg.DirectRetention}, "direct-retention", "keep direct messages this long")
	fs.Var(days{&cfg.TombstoneRetention}, "tombstone-retention", "keep tombstones this long")
	fs.Var(days{&cfg.MaintenanceInterval}, "maintenance-interval", "how often retention and task-room closing run")

	fs.StringVar(&cfg.AccessProvider, "access-provider", "static", "repository access provider: static or gitlab")
	fs.StringVar(&cfg.AccessConfig, "access-config", "", "JSON file of the static access provider")
	fs.StringVar(&cfg.GitLabURL, "gitlab-url", "", "GitLab base URL for the gitlab access provider")
	fs.StringVar(&cfg.GitLabToken, "gitlab-token", "", "read-only GitLab token (prefer the environment variable)")
	fs.IntVar(&cfg.GitLabMinAccessLevel, "gitlab-min-access-level", 20, "lowest GitLab membership level that reads a repository")
	cfg.AccessCacheTTL = 5 * time.Minute
	fs.Var(days{&cfg.AccessCacheTTL}, "access-cache-ttl", "how long positive access answers are cached")

	fs.StringVar(&cfg.TaskProvider, "task-provider", "pattern", "task provider: pattern or jira")
	fs.StringVar(&cfg.TaskKeyPattern, "task-key-pattern", providers.DefaultKeyPattern, "regular expression of ticket keys")
	fs.StringVar(&cfg.JiraURL, "jira-url", "", "Jira base URL for the jira task provider")
	fs.StringVar(&cfg.JiraUser, "jira-user", "", "Jira user for basic authentication (Jira Cloud); empty sends the token as bearer")
	fs.StringVar(&cfg.JiraToken, "jira-token", "", "read-only Jira token (prefer the environment variable)")

	cfg.TurnRetention = 90 * 24 * time.Hour
	cfg.SummaryRetention = 365 * 24 * time.Hour
	cfg.AccessLogRetention = 365 * 24 * time.Hour
	cfg.ScannerTimeout = 2 * time.Minute
	cfg.SummaryDelay = 15 * time.Minute
	fs.Var(days{&cfg.TurnRetention}, "turn-retention", "keep transcript turns this long, unless their session is pinned")
	fs.Var(days{&cfg.SummaryRetention}, "summary-retention", "keep session summaries this long, unless their session is pinned")
	fs.Var(days{&cfg.AccessLogRetention}, "access-log-retention", "keep the transcript access log this long")
	fs.IntVar(&cfg.MaxTurnSize, "max-turn-size", 8<<20, "largest accepted turn upload in bytes")
	fs.BoolVar(&cfg.SearchTrigram, "search-trigram", true, "find parts of identifiers with pg_trgm when PostgreSQL has it or allows creating it")

	fs.StringVar(&cfg.S3Endpoint, "s3-endpoint", "", "S3-compatible endpoint for large turn bodies (URL or host:port); empty keeps them in PostgreSQL")
	fs.StringVar(&cfg.S3Bucket, "s3-bucket", "", "bucket for turn bodies")
	fs.StringVar(&cfg.S3Region, "s3-region", "", "region of the bucket")
	fs.StringVar(&cfg.S3AccessKey, "s3-access-key", "", "access key; empty uses AWS_*/MINIO_* variables or the instance role")
	fs.StringVar(&cfg.S3SecretKey, "s3-secret-key", "", "secret key (prefer the environment variable)")
	fs.BoolVar(&cfg.S3Insecure, "s3-insecure", false, "use plain HTTP for a host:port endpoint")
	fs.IntVar(&cfg.S3Threshold, "s3-threshold", 64<<10, "turn bodies of at least this many bytes go to object storage")

	fs.StringVar(&cfg.ScannerCommand, "scanner-command", "",
		"secret scanner run per uploaded turn, {file} is the turn's text, else standard input; empty turns the re-scan off")
	fs.Var(days{&cfg.ScannerTimeout}, "scanner-timeout", "time limit of one scan")

	fs.StringVar(&cfg.SummarizerURL, "summarizer-url", "", "OpenAI-compatible API base URL for session summaries; empty turns them off")
	fs.StringVar(&cfg.SummarizerModel, "summarizer-model", "", "model that writes summaries")
	fs.StringVar(&cfg.SummarizerAPIKey, "summarizer-api-key", "", "API key of the summarizer (prefer the environment variable)")
	fs.Int64Var(&cfg.SummarizerDailyTokens, "summarizer-daily-tokens", 1_000_000, "tokens the summarizer may use per UTC day, across replicas")
	fs.IntVar(&cfg.SummarizerMaxInput, "summarizer-max-input", 100_000, "characters of a session's turns sent to the summarizer")
	fs.Var(days{&cfg.SummaryDelay}, "summary-delay", "summarize a session this long after it ended or went silent")
	registerWebFlags(fs, &cfg.Web)
	return fs
}

// ParseFlags parses args, then fills every flag not given on the command
// line from its environment variable.
func ParseFlags(fs *flag.FlagSet, args []string, getenv func(string) string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		if set[f.Name] {
			return
		}
		if v := getenv(EnvName(f.Name)); v != "" {
			if err := f.Value.Set(v); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", EnvName(f.Name), err))
			}
		}
	})
	return errors.Join(errs...)
}

// Validate checks the configuration for the server command.
func (c *Config) Validate() error {
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("--database-url is required"))
	}
	if c.RoomLimit < 1 {
		errs = append(errs, errors.New("--room-limit must be at least 1"))
	}
	if c.SessionSilentEnd < silentSession {
		errs = append(errs, fmt.Errorf("--session-silent-end must be at least %s", silentSession))
	}
	if c.MaintenanceInterval <= 0 {
		errs = append(errs, errors.New("--maintenance-interval must be positive"))
	}
	for _, k := range c.scopeKinds() {
		if !slices.Contains(api.ScopeKinds, k) {
			errs = append(errs, fmt.Errorf("--scope-kinds: unknown kind %q", k))
		}
	}
	if c.ResponsibilityMaxTerm < 0 {
		errs = append(errs, errors.New("--responsibility-max-term must not be negative"))
	}
	if c.OIDCIssuer == "" && !c.DevAuth {
		errs = append(errs, errors.New("--oidc-issuer is required unless --dev-auth is set"))
	}
	if c.TurnRetention <= 0 || c.SummaryRetention <= 0 || c.AccessLogRetention <= 0 {
		errs = append(errs, errors.New("--turn-retention, --summary-retention and --access-log-retention must be positive"))
	}
	if c.MaxTurnSize < 1<<10 {
		errs = append(errs, errors.New("--max-turn-size must be at least 1024"))
	}
	if c.S3Endpoint != "" && c.S3Bucket == "" {
		errs = append(errs, errors.New("--s3-bucket is required with --s3-endpoint"))
	}
	if c.SummarizerURL != "" && c.SummarizerModel == "" {
		errs = append(errs, errors.New("--summarizer-model is required with --summarizer-url"))
	}
	errs = append(errs, c.validateWeb()...)
	return errors.Join(errs...)
}

// ServiceAccounts builds the reviewer of in-cluster agents' tokens; nil when
// none are configured.
func (c *Config) ServiceAccounts() (auth.ServiceAccountReviewer, error) {
	if c.ServicesConfig == "" {
		return nil, nil
	}
	services, err := auth.LoadServices(c.ServicesConfig)
	if err != nil {
		return nil, err
	}
	return auth.NewTokenReview(auth.TokenReviewConfig{
		APIServer: c.KubernetesAPI, Audience: c.ServiceAccountAudience, Services: services,
	})
}

// LoadSessionConfig reads the session configuration published to helpers;
// the zero configuration when none is configured. It refuses unknown
// fields and every source that is not a built-in derivation, because the
// server must never make a helper run a command or read a variable or
// file.
func (c *Config) LoadSessionConfig() (api.SessionConfig, error) {
	var out api.SessionConfig
	if c.SessionConfig == "" {
		return out, nil
	}
	data, err := os.ReadFile(c.SessionConfig)
	if err != nil {
		return out, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%s: %w", c.SessionConfig, err)
	}
	if err := out.Validate(); err != nil {
		return out, fmt.Errorf("%s: %w", c.SessionConfig, err)
	}
	return out, nil
}

// Memory builds the configured object storage, scanner and summarizer;
// each is nil when not configured.
func (c *Config) Memory() (*blob.S3, scan.Scanner, summary.Summarizer, error) {
	var (
		objects *blob.S3
		scanner scan.Scanner
		sum     summary.Summarizer
	)
	if c.S3Endpoint != "" {
		s3, err := blob.NewS3(blob.Config{Endpoint: c.S3Endpoint, Bucket: c.S3Bucket, Region: c.S3Region,
			AccessKey: c.S3AccessKey, SecretKey: c.S3SecretKey, Insecure: c.S3Insecure})
		if err != nil {
			return nil, nil, nil, err
		}
		objects = s3
	}
	if c.ScannerCommand != "" {
		cmd, err := scan.NewCommand(c.ScannerCommand, c.ScannerTimeout)
		if err != nil {
			return nil, nil, nil, err
		}
		scanner = cmd
	}
	if c.SummarizerURL != "" {
		o, err := summary.NewOpenAI(summary.OpenAIConfig{BaseURL: c.SummarizerURL, Model: c.SummarizerModel,
			APIKey: c.SummarizerAPIKey})
		if err != nil {
			return nil, nil, nil, err
		}
		sum = o
	}
	return objects, scanner, sum, nil
}

// Providers builds the configured access and task providers.
func (c *Config) Providers() (providers.AccessProvider, providers.TaskProvider, error) {
	var access providers.AccessProvider
	switch c.AccessProvider {
	case "static":
		if c.AccessConfig == "" {
			return nil, nil, errors.New("--access-config is required for the static access provider")
		}
		p, err := providers.LoadStatic(c.AccessConfig)
		if err != nil {
			return nil, nil, err
		}
		access = p
	case "gitlab":
		p, err := providers.NewGitLab(providers.GitLabConfig{
			BaseURL: c.GitLabURL, Token: c.GitLabToken,
			MinAccessLevel: c.GitLabMinAccessLevel, CacheTTL: c.AccessCacheTTL,
		})
		if err != nil {
			return nil, nil, err
		}
		access = p
	default:
		return nil, nil, fmt.Errorf("unknown access provider %q", c.AccessProvider)
	}
	var tasks providers.TaskProvider
	switch c.TaskProvider {
	case "pattern":
		p, err := providers.NewPattern(c.TaskKeyPattern)
		if err != nil {
			return nil, nil, err
		}
		tasks = p
	case "jira":
		p, err := providers.NewJira(providers.JiraConfig{
			BaseURL: c.JiraURL, User: c.JiraUser, Token: c.JiraToken, KeyPattern: c.TaskKeyPattern,
		})
		if err != nil {
			return nil, nil, err
		}
		tasks = p
	default:
		return nil, nil, fmt.Errorf("unknown task provider %q", c.TaskProvider)
	}
	return access, tasks, nil
}
