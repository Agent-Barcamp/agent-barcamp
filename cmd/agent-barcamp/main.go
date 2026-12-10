// Command agent-barcamp is the server, the workstation helper and the MCP
// server of Agent Barcamp, selected by subcommand.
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

	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
)

const usage = `usage: agent-barcamp <command> [flags]

commands:
  server   run the server (server migrate: apply database migrations and exit)
  agent    run the workstation helper
  mcp      serve the MCP tools and the Codex statusline provider on stdio
  hook     handle a harness hook: hook <harness> <event>
  version  print the version
`

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Println(version)
		return 0
	case "server":
		return runServer(args[1:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "agent-barcamp: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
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
