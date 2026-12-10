package server

import (
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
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

	OperatorsGroup string
	AdminsGroup    string
	GeneralRoom    string
	RoomLimit      int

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

	fs.StringVar(&cfg.OperatorsGroup, "operators-group", "", "group that reads every task room and the general room")
	fs.StringVar(&cfg.AdminsGroup, "admins-group", "", "group that may delete anything and revoke any workstation")
	fs.StringVar(&cfg.GeneralRoom, "general-room", "general", "name of the general room")
	fs.IntVar(&cfg.RoomLimit, "room-limit", 10, "repo and task rooms a session may join")

	cfg.TaskIdleClose = 14 * 24 * time.Hour
	cfg.TaskRetention = 30 * 24 * time.Hour
	cfg.RepoRetention = 90 * 24 * time.Hour
	cfg.DirectRetention = 30 * 24 * time.Hour
	cfg.TombstoneRetention = 365 * 24 * time.Hour
	cfg.MaintenanceInterval = 10 * time.Minute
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
	if c.MaintenanceInterval <= 0 {
		errs = append(errs, errors.New("--maintenance-interval must be positive"))
	}
	if c.OIDCIssuer == "" && !c.DevAuth {
		errs = append(errs, errors.New("--oidc-issuer is required unless --dev-auth is set"))
	}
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
