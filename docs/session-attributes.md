# Session attributes and rooms

## Overview

Every session carries a few fixed fields that rooms and access control depend on: its id, its owner, its harness and harness session id, its state, whether it is private, its start, end and last heartbeat, and its **repositories**: the one it works in now and every one it worked in. Each transcript turn carries the repositories it touched, the key of access control (see [the design](./design.md#repositories-of-a-turn)). Everything else a session tells others, such as its branch, its ticket or what it is working on, is a configured **attribute**: an ordered list of `{name, label, value, visibility}` that presence, the status line, the web UI and the MCP tools show as they are, and that session lists, presence and search filter by (`name=value`).

Which attributes a session has, where their values come from and which rooms it joins at start is configuration, so each organization and team can follow its own workflow. Two places configure it:

- the **workstation's** `config.json` in the helper's configuration folder, which an organization's plugin or provisioning tool writes, as it writes `server` today, and which may use every source, including environment variables, git configuration and commands;
- the **server's** session configuration (`--session-config`), which the server publishes to every helper and which may only declare attributes, switch built-in derivations and set room rules.

Without any configuration, a session has a `branch` and a `workstation` attribute and joins the room of its repository and `general`. Ticket keys are an organization's convention, so there is no ticket attribute and no ticket room until you configure one; [the example below](#reproduce-the-behaviour-before-attributes) does.

## Configuration

Both places share one schema. The workstation's `config.json` (`~/.config/agent-barcamp/` on Linux, `~/Library/Application Support/agent-barcamp/` on macOS) also holds `server`, `repository` and `forge`:

```json
{
  "server": "https://<barcamp-host>",
  "repository": {"remote": "origin", "pattern": "^mirrors/(.+)$", "replace": "$1"},
  "forge": "github",
  "attributes": [
    {"name": "branch", "label": "Branch", "source": {"type": "git_branch"}},
    {"name": "ticket", "label": "Ticket", "source": {"type": "branch_regex", "pattern": "([A-Z][A-Z0-9]+-\\d+)"}},
    {"name": "working_on", "label": "Working on", "source": {"type": "working_on"}},
    {"name": "team", "label": "Team", "source": {"type": "env", "var": "TEAM"}},
    {"name": "email", "label": "E-mail", "visibility": "owner", "source": {"type": "git_config", "key": "user.email"}},
    {"name": "on_call", "label": "On call", "max_length": 40,
     "source": {"type": "command", "command": ["<on-call-tool>", "--me"], "timeout": "2s"}}
  ],
  "rooms": {
    "repository": true,
    "general": true,
    "rules": [{"kind": "task", "attribute": "ticket"}]
  }
}
```

### Attributes

| Field | Meaning |
|---|---|
| `name` | 1 to 40 lower-case letters, digits and `_`, starting with a letter; unique |
| `label` | What people read; defaults to the name; at most 60 characters |
| `visibility` | `readers` (default): everyone who may read the session; `owner`: only the session's owner |
| `max_length` | Cap of the value in characters; default 200, at most 500 |
| `source` | Where the value comes from (below) |
| `disabled` | `true` switches off an attribute of the same name that the server declares |

A value is one line: line breaks become spaces, and it is cut to `max_length`. Attributes without a value are left out. Values pass through the helper's redactor before they leave the workstation. A session has at most 32 attributes.

### Sources

Built-in derivations, which both places may use:

| `type` | Value | Parameters |
|---|---|---|
| `git_branch` | The branch checked out in the session's directory | |
| `branch_regex` | The first match of `pattern` in the branch name, or its first capture group | `pattern` (RE2) |
| `workstation` | The workstation's enrolled name, else its host name | |
| `working_on` | What the session works on: see [What a session works on](#what-a-session-works-on); from the transcript and the agent | |
| `recent_paths` | Files edited in the last turns, relative to the session's directory, newest first; from the transcript | `turns` (default 3) |
| `change_request` | The URL of the open pull or merge request of the branch; off unless the workstation sets `forge` | |

Local sources, which only the workstation's `config.json` may use:

| `type` | Value | Parameters |
|---|---|---|
| `env` | The helper's environment variable | `var` |
| `git_config` | `git config --get <key>` in the session's directory | `key` |
| `command` | The standard output of the command, run in the session's directory; the error output is discarded | `command` (argument list, no shell), `timeout` (default `2s`, at most `10s`) |

The helper reads at most 4 KiB of a command's output. It computes attributes when a session registers and at every heartbeat (about every 45 seconds), and sends them when they changed; it runs a `command` or `change_request` source at most every 5 minutes per session and reuses the value meanwhile.

`change_request` asks the forge's command-line tool, which must be installed and signed in: `forge: "github"` runs `gh pr view --json url,state`, `forge: "gitlab"` runs `glab mr view --output json`. Only the workstation can set `forge`, so a server that declares a `change_request` attribute never makes a workstation without one run anything.

### What a session works on

A session is known by its `working_on` attribute (people and the tools name it so, else by its branch, else by the start of its id). Its value is the first of:

1. the title the person gave the session (in Claude Code with `/rename`);
2. what the session's agent said it works on with the `barcamp_working_on` tool: one line, control characters removed; longer than 40 characters is refused, and what was set before stays; an empty text clears it;
3. the title the harness generated;
4. the first line of the latest prompt.

The value is at most 40 characters: a longer title or prompt is cut at a word boundary, a single longer word hard. The ticket key is not part of it. An attribute named `ticket` that readers may see is shown as its own field beside the session's handle and owner (`quiet-heron · Lee · PROJ-319`). Values that helpers stored before this, up to 80 characters with the ticket in front, are shown without the ticket and cut the same way.

The title from `/rename` has the same limit. In Claude Code, the plugin refuses a longer `/rename` while an attribute uses the `working_on` source. A name set another way, such as with `claude --name` or before the plugin checked it, is cut like the other fallbacks, and the person is told once, at a prompt.

The agent's text exists because generated titles are made early and never follow the work, and a new session has only a placeholder such as `weathering-fox` or an id prefix. The `UserPromptSubmit` hook therefore reminds the agent once, in one line, while the session has neither the person's nor the agent's name and its generated title is missing or such a placeholder, and once more when the branch changed since the agent set its text. It reminds only where an attribute uses the `working_on` source, never for a private session, and never against the person's own title. The helper keeps the text per session, never for a private session (making a session private clears it), and hides it while a turn is held, like the titles.

### Repository

`repository` says how the helper reads a repository, the access-control key, from a directory, both the session's and those its turns touch: the path of the Git remote `remote` (default `origin`, else the first remote), such as `group/project`. When `pattern` matches that path, the path becomes the expansion of `replace` (default `$1`); otherwise it stays. Use it when a mirror's path differs from the path your access provider knows. Only the workstation configures it.

### Rooms

| Field | Meaning |
|---|---|
| `repository` | Join the room of the repository the session works in, and of every repository its turns touch (default `true`) |
| `general` | Join the general room (default `true`); the server still lets only its configured group in |
| `rules` | `{"kind": "repo" or "task", "attribute": "<name>"}`: join the room of that kind keyed by the attribute's value, when it has one |

The helper only **proposes** rooms. Room kinds, and the providers that decide who may read them, stay server configuration: a `repo` room needs a repository the access provider (`--access-provider`) knows, and a `task` room a key that matches the server's `--task-key-pattern` and that its task provider (`--task-provider`) knows. The server joins the proposed rooms it can authorize and refuses the others, with a reason, in the registration's `refused` list, which the helper logs; an attribute's pattern on the workstation can never create a room the server cannot authorize. Rooms of other kinds are refused.

The status line shows the joined rooms in this order: the repository's room, the rule rooms in rule order, `general`, then the rooms of other repositories the session's turns touched and rooms joined later with `barcamp_join`.

## Precedence

The helper combines the two places for every session:

1. **Attributes**: the server's declarations in their order; a workstation declaration of the same name replaces the server's in place (`"disabled": true` removes it), and the workstation's other declarations follow in their order. When neither place declares attributes, the defaults apply: `branch` (`git_branch`) and `workstation` (`workstation`).
2. **Room switches** (`repository`, `general`): the workstation's value, else the server's, else `true`.
3. **Room rules**: the workstation's list when it sets one, even an empty one, else the server's.
4. `server`, `repository` and `forge` come only from the workstation.

The helper reads `config.json` again at every heartbeat, so a plugin that rewrites it needs no restart; it fetches the server's configuration at most every 5 minutes. A `config.json` that does not validate is logged once and its attributes and rooms are ignored; its `server` still counts.

## Security boundary

The server's configuration reaches every workstation, so it must not be able to make a workstation do anything:

- The server accepts only built-in derivations in `--session-config` and refuses to start with an `env`, `git_config`, `command` or unknown source, or with any unknown field.
- The helper checks the configuration it fetches the same way and ignores it as a whole when it names anything else. The wire type has no field for a command, a variable or a key, so even an unchecked declaration has nothing to run.
- Built-in derivations read only what the helper already reads: the branch, the workstation's name, and the transcript it captures anyway. `branch_regex` uses RE2, which runs in linear time.

## Privacy

- **Visibility**: an `owner` attribute is shown only to the session's owner, in every view of the API and the web UI, is left out of presence events, and a filter by it matches only the owner's own sessions, so others cannot probe its value.
- **Private sessions**: `working_on` and `recent_paths` come from the transcript and the agent. The helper never computes them for a private session, and the server drops every attribute marked as transcript-derived when a session is private or turns private.
- **Caps**: every value is one line of at most `max_length` characters (500 at most, also enforced by the server).
- **Workstation name**: hide it by not configuring a `workstation` attribute, or with `{"name": "workstation", "disabled": true}` on the workstation.
- `recent_paths` lists only files inside the session's directory, relative to it, so no local path outside the repository leaves the workstation.

## Reproduce the behaviour before attributes

Until 0.5.0 every session had a branch, a ticket from the branch name and its workstation's name, and joined the room of its ticket. This server configuration (`--session-config`, or `sessionConfig` in the Helm chart) does the same for every workstation:

```json
{
  "attributes": [
    {"name": "branch", "label": "Branch", "source": {"type": "git_branch"}},
    {"name": "ticket", "label": "Ticket", "source": {"type": "branch_regex", "pattern": "[A-Z][A-Z0-9]+-\\d+"}},
    {"name": "workstation", "label": "Workstation", "source": {"type": "workstation"}}
  ],
  "rooms": {
    "rules": [{"kind": "task", "attribute": "ticket"}]
  }
}
```

Keep the server's task configuration as it is: `--task-provider` (`BARCAMP_TASK_PROVIDER`) and `--task-key-pattern` (`BARCAMP_TASK_KEY_PATTERN`) still decide which task keys exist, who may read their rooms and when they close. The `ticket` attribute's pattern only proposes keys; use the same pattern in both places, so that every proposed key is one the server accepts.

| Before 0.5.0 | Now |
|---|---|
| `agent-barcamp agent --ticket-pattern <regex>` | A `ticket` attribute with `branch_regex` and a `task` room rule, in the server's or the workstation's configuration |
| `--task-key-pattern`, `--task-provider`, Jira settings | Unchanged; they validate and authorize the keys that room rules propose |
| Ticket room joined from the branch | `{"kind": "task", "attribute": "ticket"}` |
| `workstation`, `branch`, `ticket` fields of a session | Attributes of those names |
| `?ticket=` on `GET /api/v1/sessions` and `GET /api/v1/search` | `?attribute=ticket=<key>` |

## Migration and compatibility

- Database migration `0005_session_attributes.sql` moves each existing session's workstation name, branch and ticket into attributes of the same names (`readers` visibility) and drops the old columns, so pages, filters and searches of old sessions keep working. Roll the server out with all replicas replaced at once, or accept that old replicas fail session reads until they are gone.
- Helpers before 0.5.0 send `branch` and `ticket` instead of attributes. The server maps them to `workstation`, `branch` and `ticket` attributes and joins the repository, ticket and general rooms as before, and a heartbeat with a new branch or ticket updates them and joins the new ticket's room. The server accepts this until 0.7.0.
- Helpers from 0.5.0 on talk to a server before 0.5.0 without a session configuration (it answers `404`, which counts as none); upgrade the server first.

## See also

- [The design](./design.md) for identity, rooms and permissions
- [The API](./api.md) for the endpoints and wire types
- [The plugins](./plugins.md) for the helper's configuration folder
- [Deployment](./deployment.md) for the server's flags and the Helm chart
