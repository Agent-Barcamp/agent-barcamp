// Command agent-barcamp is the server, the workstation helper, the MCP
// server and the A2A connector of Agent Barcamp, selected by subcommand.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/connector"
	"github.com/Agent-Barcamp/agent-barcamp/internal/hook"
	"github.com/Agent-Barcamp/agent-barcamp/internal/mcp"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
	"github.com/Agent-Barcamp/agent-barcamp/internal/statusline"
)

const usage = `usage: agent-barcamp <command> [flags]

commands:
  server         run the server (server migrate: apply database migrations and exit)
  a2a-connector  make in-cluster A2A agents participants: a2a-connector --config <file>
  agent          run the workstation helper
  enrol          sign in and enrol this workstation: enrol [--server <url>] [--name <machine>] [--replace]
  mcp            serve the MCP tools and the Codex statusline provider on stdio
  hook           handle a harness hook: hook <harness> <event>, or hook git prepare-commit-msg <file> [source]
  git            install-hook: add the Agent-Session commit trailer in this repository
  statusline     print the classic Claude Code status line: statusline claude-code
  off, on        switch Agent Barcamp off or on, on this workstation and for your account
  private        always: every new session starts private; default: sessions keep memory again
  version        print the version
`

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// the helper reports it, and a newer release replaces an older helper
	agent.Version = version
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "version":
		fmt.Println(version)
		return 0
	case "server":
		return runServer(args[1:])
	case "a2a-connector":
		return runConnector(ctx, args[1:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	case "agent":
		return runAgent(ctx, args[1:])
	case "enrol", "enroll":
		return runEnrol(ctx, args[1:])
	case "hook":
		return runHook(ctx, args[1:])
	case "git":
		return runGit(ctx, args[1:])
	case "statusline":
		return runStatusline(ctx, args[1:])
	case "off", "on":
		return runSwitch(ctx, args[0])
	case "private":
		switch {
		case len(args) == 2 && args[1] == "always":
			return runSwitch(ctx, agent.SwitchMemoryAlways)
		case len(args) == 2 && args[1] == "default":
			return runSwitch(ctx, agent.SwitchMemoryDefault)
		}
		fmt.Fprintln(os.Stderr, "usage: agent-barcamp private always|default")
		return 2
	case "mcp":
		if err := mcp.Run(ctx, version); err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "agent-barcamp mcp: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "agent-barcamp: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// runSwitch flips one of the person's switches (agent.Switch).
func runSwitch(ctx context.Context, which string) int {
	paths, err := agent.DefaultPaths()
	if err == nil {
		exe, _ := os.Executable()
		err = agent.Switch(ctx, which, agent.SwitchOptions{Paths: paths, Exe: exe})
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp: %v\n", err)
		return 1
	}
	return 0
}

// runServer runs "agent-barcamp server [migrate] [flags]". Every flag falls
// back to its BARCAMP_* environment variable.
func runServer(args []string) int {
	migrateOnly := len(args) > 0 && args[0] == "migrate"
	if migrateOnly {
		args = args[1:]
	}
	var cfg server.Config
	fs := server.NewFlagSet(&cfg)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: agent-barcamp server [migrate] [flags]\n\n"+
			"Every flag falls back to the environment variable %s<FLAG> (for example %s).\n\n",
			server.EnvPrefix, server.EnvName("database-url"))
		fs.PrintDefaults()
	}
	if err := server.ParseFlags(fs, args, os.Getenv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "agent-barcamp server:", err)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("version", version)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	if migrateOnly {
		if cfg.DatabaseURL == "" {
			err = errors.New("--database-url is required")
		} else {
			err = server.Migrate(ctx, cfg.DatabaseURL)
		}
	} else {
		err = server.Run(ctx, cfg, log)
	}
	if err != nil {
		log.Error("server failed", "err", err)
		return 1
	}
	return 0
}

// runConnector runs "agent-barcamp a2a-connector --config <file>". The
// config path falls back to BARCAMP_CONNECTOR_CONFIG.
func runConnector(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("a2a-connector", flag.ContinueOnError)
	path := fs.String("config", os.Getenv("BARCAMP_CONNECTOR_CONFIG"), "connector configuration file (JSON)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("version", version)
	if *path == "" {
		fmt.Fprintln(os.Stderr, "agent-barcamp a2a-connector: --config is required")
		return 2
	}
	cfg, err := connector.LoadConfig(*path)
	if err != nil {
		log.Error("configuration", "err", err)
		return 2
	}
	if err := connector.New(cfg, log).Run(ctx); err != nil {
		log.Error("connector failed", "err", err)
		return 1
	}
	return 0
}

func runAgent(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	server := fs.String("server", "", "server whose credential to use, when several are stored (default $AGENT_BARCAMP_SERVER, else the server of config.json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	paths, err := agent.DefaultPaths()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp agent: %v\n", err)
		return 1
	}
	a, err := agent.New(agent.Config{Paths: paths, Server: *server, Log: os.Stderr})
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp agent: %v\n", err)
		return 2
	}
	if err := a.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		if errors.Is(err, agent.ErrAlreadyRunning) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "agent-barcamp agent: %v\n", err)
		return 1
	}
	return 0
}

func runEnrol(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("enrol", flag.ContinueOnError)
	o := agent.EnrolOptions{Out: os.Stderr}
	fs.StringVar(&o.Server, "server", "", "server URL, such as https://barcamp.example.org (default $AGENT_BARCAMP_SERVER, else the server of config.json)")
	fs.StringVar(&o.Name, "name", "", "this workstation's name (default the host name)")
	fs.BoolVar(&o.Replace, "replace", false, "replace another of your workstations with the same name")
	fs.StringVar(&o.DevPerson, "dev-person", "", "sign in as <person>[:<group>,...] on a server run with --dev-auth")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	paths, err := agent.DefaultPaths()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp enrol: %v\n", err)
		return 1
	}
	o.ConfigDir = paths.Config
	if o.Server == "" {
		o.Server = agent.DefaultServer(paths.Config, os.Getenv)
	}
	path, err := agent.Enrol(ctx, o)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp enrol: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Enrolled as %q; credential stored in %s\n", o.Name, path)
	return 0
}

func runStatusline(ctx context.Context, args []string) int {
	if len(args) != 1 || args[0] != "claude-code" {
		fmt.Fprint(os.Stderr, "usage: agent-barcamp statusline claude-code\n")
		return 2
	}
	paths, err := agent.DefaultPaths()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp statusline: %v\n", err)
		return 1
	}
	if err := statusline.ClaudeCode(ctx, agent.Dial(paths.Socket), os.Stdin, os.Stdout, os.Getenv); err != nil {
		return 1
	}
	return 0
}

func runHook(ctx context.Context, args []string) int {
	if len(args) >= 2 && args[0] == "git" && args[1] == "prepare-commit-msg" {
		return runCommitHook(ctx, args[2:])
	}
	if len(args) != 2 {
		fmt.Fprint(os.Stderr, "usage: agent-barcamp hook <claude-code|codex> <event>\n")
		return 2
	}
	// a hook never fails the harness; problems go to standard error only
	if err := hook.Run(ctx, args[0], args[1], hook.Options{}); err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp hook: %v\n", err)
	}
	return 0
}

// runCommitHook runs "hook git prepare-commit-msg <file> [source [sha]]".
// It never fails the commit.
func runCommitHook(ctx context.Context, args []string) int {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, "usage: agent-barcamp hook git prepare-commit-msg <file> [source]\n")
		return 0
	}
	source := ""
	if len(args) > 1 {
		source = args[1]
	}
	paths, err := agent.DefaultPaths()
	if err == nil {
		var dir string
		if dir, err = os.Getwd(); err == nil {
			err = hook.PrepareCommitMsg(ctx, paths, dir, args[0], source)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-barcamp hook git: %v\n", err)
	}
	return 0
}

func runGit(ctx context.Context, args []string) int {
	if len(args) < 1 || args[0] != "install-hook" {
		fmt.Fprint(os.Stderr, "usage: agent-barcamp git install-hook [--exe <path>]\n")
		return 2
	}
	fs := flag.NewFlagSet("git install-hook", flag.ContinueOnError)
	exe := fs.String("exe", "", "agent-barcamp binary the hook runs (default: this binary)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *exe == "" {
		self, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent-barcamp git: %v\n", err)
			return 1
		}
		*exe = self
	}
	dir, err := os.Getwd()
	if err == nil {
		var path string
		if path, err = hook.InstallGitHook(ctx, dir, *exe); err == nil {
			fmt.Fprintf(os.Stderr, "Installed %s\n", path)
			return 0
		}
	}
	fmt.Fprintf(os.Stderr, "agent-barcamp git: %v\n", err)
	return 1
}
