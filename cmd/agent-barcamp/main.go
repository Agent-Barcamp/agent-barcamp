// Command agent-barcamp is the server, the workstation helper and the MCP
// server of Agent Barcamp, selected by subcommand.
package main

import (
	"fmt"
	"os"
)

const usage = `usage: agent-barcamp <command> [flags]

commands:
  server   run the server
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
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "agent-barcamp: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
