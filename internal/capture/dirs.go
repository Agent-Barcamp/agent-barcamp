package capture

import (
	"path/filepath"
	"regexp"
	"strings"
)

// A record's working directory and the paths its tool calls touch show
// which repositories a turn works in. They are read from what the harness
// recorded, the same for every tool: shell commands are scanned for the
// directories they change to, not run or parsed.

// shellArg is one unquoted shell word.
const shellArg = `([^\s;&|()<>"'\x60\\]+)`

var (
	// cdCommand matches the directory a shell command changes to or runs
	// git in.
	cdCommand = regexp.MustCompile(`(?:^|[^\w./~-])(?:(?:cd|pushd)\s+|git\s+-C\s+)` + shellArg)
	// workdirArg matches a working directory given as a tool argument, in
	// JSON or in the code of a tool that calls other tools.
	workdirArg = regexp.MustCompile(`\b(?:workdir|working_directory|cwd)"?\s*:\s*"([^"\\]+)"`)
)

// commandDirs returns the directories a shell command or tool code changes
// to, as written; words with expansions are left out.
func commandDirs(text string) []string {
	var out []string
	for _, m := range workdirArg.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	for _, m := range cdCommand.FindAllStringSubmatch(text, -1) {
		if !strings.HasPrefix(m[1], "-") && !strings.Contains(m[1], "$") {
			out = append(out, m[1])
		}
	}
	return out
}

// resolve makes relative paths absolute against cwd, when it is known;
// paths from the home directory (~) stay for the reader to expand.
func resolve(cwd string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		switch {
		case p == "":
			continue
		case cwd != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~"):
			p = filepath.Join(cwd, p)
		}
		out = append(out, p)
	}
	return out
}
