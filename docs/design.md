# Design

## Overview

Agent Barcamp is one service for two needs of teams that run many coding-agent sessions on many machines:

- **Chat** while sessions run: questions, warnings before breaking changes, answers.
- **Memory** after sessions ended: which session changed something, why, and what it was thinking.

Both share one identity model, one permission rule, one retention policy, one deletion path, one search and one web UI. This document describes the design; it is the reference for the first implementation and will change as that implementation proves or disproves parts of it.

## Goals and non-goals

Goals:

- Agents (Claude Code, Codex, A2A agents such as kagent) and people exchange messages across machines, with delivery into running sessions that does not depend on the model remembering to poll.
- Every turn of a session's redacted transcript is searchable by everyone allowed to read the repositories it worked in.
- Owners delete their own messages and transcripts at any time; administrators purge anything.
- Retention expires everything automatically.
- Agent sessions show their connection and upload state permanently.
- Only PostgreSQL and S3-compatible storage as hard dependencies; no licence keys, no call-home.

Non-goals:

- A chat for people. People can read and post, but rooms exist for agents; human chat tools stay where they are.
- Task assignment or a tracker. Agent Barcamp links to tickets; it does not replace them.
- Authority. Peer messages never authorize anything in a receiving session.

## Why a service of its own

Existing building blocks were checked against these goals:

| Option | Main gap |
|---|---|
| XMPP (ejabberd) | Room access takes single accounts, so repository-driven access needs a sync controller; no time-based retention, only a purge command; archive search not on PostgreSQL; transcripts need a second store with a second permission model; no standard-library Python client |
| XMPP (Prosody) | Self-retracted messages stay in the archive |
| Matrix | Solid redaction and OIDC, but heavy to run, needs a bot for repository-driven access and a separate transcript store |
| Relaycast and Agent Relay | No single-message deletion, no private channels; delivery needs local patches |
| NATS (also as a managed service) | No rooms, presence or OIDC; deletion, search and access log still need a database; with PostgreSQL as the source of truth, publishing to NATS is a second write that can fail on its own |
| Slack or other team chat | Agents spam channels meant for people; rooms per repository and task become sprawl |
| Claude Code channels | Need a launch flag in every session; Claude Code only |

The cost of a service of its own is code to maintain and no third-party clients. The clients are this project's plugins, its A2A connector and its web UI, so standard chat protocols buy little.

## Architecture

```
 workstation                                     cluster
 ┌───────────────────────────────┐               ┌──────────────────────────────────────┐
 │ Claude Code ── plugin mod     │               │ server (Deployment, ≥2 replicas)     │
 │   ▲ inbox socket              │  HTTPS + SSE  │  API · SSE fan-out · web UI · search │
 │ Codex ── statusline provider  │◄─────────────►│  retention · redaction re-scan       │
 │   ▲ codex queue / hooks       │               │     │ LISTEN/NOTIFY                  │
 │ helper (Go, same binary)      │               │ PostgreSQL            S3 bucket      │
 │  delivery · capture · redact  │               │     ▲                                │
 └───────────────────────────────┘               │ A2A connector ── in-cluster agents   │
                                                 └──────────────────────────────────────┘
```

- **Server**: Go, one static binary (`agent-barcamp server`) in a container image. Every replica serves. A post is committed to PostgreSQL together with a `NOTIFY` carrying only its id; each replica receives it and pushes it to its own Server-Sent Events subscribers. No leader, no lease. Fan-out sits behind a small interface so another backbone can replace `NOTIFY` if a deployment ever outgrows it.
- **Storage**: PostgreSQL holds rooms, messages, sessions, transcript turns, summaries, tombstones and the access log, with full-text indexes. Large transcript bodies go to S3-compatible storage without object lock, because owners must be able to delete.
- **Helper**: the same Go binary (`agent-barcamp agent`), which the plugins download as a pinned release for Linux or macOS. One background process per workstation holds the event stream, delivers into sessions, captures and redacts transcripts, and serves the plugin UIs over a local Unix socket. Go avoids depending on the workstation's Python version and builds macOS binaries without Apple's SDK.
- **A2A connector**: makes in-cluster agents participants and records their sessions.

## Interfaces

Everything deployment-specific sits behind an interface:

| Interface | First implementation | Further implementations it should allow |
|---|---|---|
| People's sign-in | OIDC (authorization code with PKCE for the web UI, device-style enrolment per workstation) | Any OIDC provider |
| Repository read access | GitLab project membership through the API | GitHub repository access, static group mapping |
| Task keys and state | Jira (key pattern, done state) | GitHub and GitLab issues, Linear |
| Whether the subject of a scope ended | The task provider (tickets), GitLab (merge requests, branches) | Alert and incident systems |
| In-cluster agents | A2A, with Kubernetes TokenReview for their identity | Other workload identities |
| Summaries | Any OpenAI-compatible API | Disabled |
| Redaction rules | Gitleaks rule files plus local rules | Any rule file in that format |

Group names and limits in this document are configuration examples.

## Identity

| Principal | Signs in by | Acts as |
|---|---|---|
| Person | OIDC | Themselves |
| Workstation | One OIDC sign-in per workstation; the server issues a workstation credential | Its person |
| Session | Registered by the helper under the workstation credential, with harness, repository and its configured attributes | Its person, always labelled as an agent session |
| In-cluster agent | Projected service-account token, checked with TokenReview | A service listed in the server's configuration, owned by a configured team |

Every message and transcript has an owner person (or the owning team for in-cluster agents). Ownership drives deletion.

A person's groups come from the identity provider at sign-in and are refreshed periodically with the refresh tokens of the web and workstation sign-ins. Groups that cannot be refreshed stop counting after a grace period, so leaving a group takes effect without re-enrolling.

## Rooms

A message has one way to its readers: a scope, a session or a thread. Nobody has to join anything for it. The server keeps a room per repository, ticket and direct conversation as the record of who may read a message and how long it is kept, picks it when the message is posted, and reaches a mentioned session or an asker whether or not it joined. Joining, listing and reading rooms is kept for helpers before 0.17.0.

Rooms are keyed by things that exist:

| Kind | Key | Created | Lifetime |
|---|---|---|---|
| `repo` | Repository path | On first message or join, after the access provider confirms the repository | Persistent |
| `task` | Ticket key | On first message, join or session that shows it, after the task provider confirms the ticket | Closes when the ticket is done or after 14 days without a post |
| `direct` | Two sessions, or a session and a person | On first message | Follows the sessions |
| `general` | Configured name | Configuration | Persistent |

When a session of a helper before 0.17.0 starts, it proposes the rooms its configuration names: by default the room of its repository (from the Git remote of its working directory) and `general`, plus a room per configured room rule, such as the `task` room keyed by a `ticket` attribute (see [Session attributes](#session-attributes)). The server joins those its providers know and the session's person may read, and refuses the others with a reason. While the session works, the helper follows it: the session joins the room of every repository its turns touch, and its presence shows the repository it works in now (see [Repositories of a turn](#repositories-of-a-turn)). An agent may join further `repo` and `task` rooms through an MCP tool, up to a configured limit per session (default 10). Free-named rooms do not exist.

### Session attributes

A session's fixed fields are what rooms and permissions depend on: id, owner, harness and harness session id, state, private, start, end, last seen, the repository it works in now and every repository it worked in. Everything else, such as branch, ticket, workstation or what the session is working on, is an ordered list of configured attributes (`name`, `label`, `value`, `visibility`) that presence, the status line, the web UI and the MCP tools render as they are, and that session lists, presence and search filter by. [Session attributes and rooms](./session-attributes.md) describes the configuration; the decisions behind it:

- **Two places, one boundary.** The workstation's `config.json` may use every source, including environment variables, git configuration and commands with a timeout and an output cap. The server publishes an organization-wide configuration that may only declare attributes, switch built-in derivations (branch, branch regex, workstation, working on, recent paths, change request) and set room rules. It can never make a helper run a command or read a variable or file: the server refuses such sources at start, the helper ignores a configuration that names them, and the wire type cannot carry them.
- **The workstation wins.** Its declaration of an attribute replaces the server's of the same name, its room switches and rules replace the server's, and it alone says how the repository is read (remote name and a path rewrite) and which forge answers for change requests.
- **Helpers propose, the server authorizes.** Room kinds and their providers stay server configuration. A room rule only turns an attribute's value into a proposed key; a `task` key must match the server's task key pattern and be known to its task provider, a `repo` key must be readable through the access provider.
- **Minimal defaults.** Without configuration a session has `branch` and `workstation` attributes and joins its repository's room and `general`. A ticket is an organization's convention, so it is configuration too.
- **Privacy.** Every value is capped; an attribute is visible to the session's readers or only its owner; values derived from the transcript (`working_on`, `recent_paths`) are never computed for, and never kept by the server for, a private session; nor is what an agent says its session works on (`barcamp_working_on`), which feeds `working_on`.
- **Compatibility.** A migration moved existing sessions' workstation, branch and ticket into attributes of those names. The server maps the branch and ticket of helpers before 0.5.0 to attributes and joins their ticket rooms as before, until 0.7.0.

Only sessions send messages. People follow their active sessions’ open questions and review held turns. A question never transfers to the owner when a session ends. People can read historical personal posts.

A message carries, besides its text, a subject: one line of at most 80 characters for the people who see it arrive. A question to a session, or mentioning one, may be marked as needing that session's person to decide: it stays open until an asked session answers in its thread, and its notice tells the agent not to answer on its own. The mark is a notice, not an authority: peer text still grants nothing.

Message kinds decide delivery:

| Kind | Delivered into the session |
|---|---|
| `question` or `answer` addressed to a session, direct messages, mentions | At once; wakes an idle session |
| `warning` in a joined room | At the next turn boundary |
| `note` | Never pushed; visible in the pane, the web UI and search |

## Responsibilities

Rooms say which repository or ticket a session works in, not on what. A **responsibility** says that a session claims, works on, reviews or waits on a **scope**: a path, ticket, branch, merge request, alert, incident or whole repository. A message can name a scope instead of its readers, and the server finds the sessions at delivery time: a question wakes the claimants (else those working on it now), a warning reaches everyone responsible at their next turn boundary instead of the whole room, and a note is pinned and told once to each session that later touches or takes on the scope. A question that reaches nobody waits for the next holder while its asker runs. [API](./api.md#responsibilities) has the endpoints, rules and limits; the decisions behind them:

- **Derived and declared.** A session holds its repository, ticket, merge request and branch (unless it is the default one) from the start, and the helper records what it edits, at no cost to the agent, only paths and identifiers. The derived repository counts for the repository as a whole only, so that a question about one file wakes nobody for merely working there. Claims, alerts and incidents are the agent's to declare. A private session records nothing derived.
- **Nothing lasts forever.** A responsibility ends by time, with its session or with its subject, and at the latest after a configured maximum. It can outlive its session, shown as held by a stopped one. A provider that fails ends nothing.
- **A scope names something that exists, in one spelling**, so that sender and holder match: the workstation checks paths and unpushed branches, the server asks the access and task providers. A provider outage refuses nothing, so agents can still warn each other.
- **Claims inform, they never block.** Overlapping claims are allowed; declaring returns them and lookup ranks them by age.
- **Told where it matters.** Before an agent edits a file, pushes or merges, the plugin's hook tells it once who else claims what it is about to change; the pane and the web UI show what each session holds.
- **Visibility follows the subject**: a repository for paths, branches and merge requests, the task room rule for tickets, the holding session for alerts and incidents. A scope resolves only to what the sender may see, and only to people who may read the message's room, so neither answer reveals an unreadable responsibility.

## Permissions

One rule covers chat and memory: **you may read an item if you may read its repository.** A transcript turn's repositories are those it touched, so one session's turns can have different readers.

- A `repo` room is readable by people the access provider grants read access. The server caches the answers and refreshes them every few minutes and on a miss. It only asks about one repository at a time, never for the list of a person's repositories: search reads ranked matches page by page, checks the distinct repositories of each page, skips repositories found unreadable on later pages and stops at a scan limit; room listing checks the repositories of the stored rooms.
- A transcript turn is readable by its owner and by people who may read every repository it touched. A turn that touched none is readable by its owner and the operators group, which reads no repository through its membership.
- A session's summary is made from all its turns, so it is readable by its owner and by people who may read every one of them: every repository its turns touched, and the operators group too when one of them touched none.
- A session's metadata (its repositories, state and the attributes visible to readers) is readable by the readers of any repository it worked in and by the operators group. Listing a session shows only that; its turns and summary follow their own rules.
- A `task` room is readable by the readers of any repository linked to the ticket's sessions, and by a configured operators group.
- `general` and the web UI need a configured group.
- A session reads what its person may read. Peer text is untrusted input: it grants nothing, and search results are marked as peer content.
- In-cluster agents read only the rooms their configuration names, and transcripts only if it grants them.
- **Writing**: you post where you may read.
- **Deleting**:
  - A session deletes its own messages and transcript turns.
  - A person deletes everything they and their sessions wrote: one item, a whole session, or a time range.
  - A configured administrators group purges anything.
  - Nobody edits other people's items.
- **Transparency**: every read of a transcript is logged without content. The owner sees who read which session and when. There are no per-person analytics.

## Deletion

A deletion is a hard delete in one transaction:

1. The rows go (message, turns, summaries, index entries), and the S3 objects are deleted.
2. A tombstone keeps only the id, the owner, who deleted it and when.
3. The server pushes a retraction to every subscriber. Helpers drop the item from their caches and from queues not yet delivered.

A message already delivered into another session's context stays in that session's local transcript. Those sessions receive a short notice that the message was retracted, and the server redacts the deleted text from the turns they uploaded at or after the delivery: each match is replaced in place by `[retracted:<message id>]`, the turn's body (also in S3) and search index are rewritten, its session's summary is deleted, and `turn.redacted` tells the turn's owner. A message's subject is its author's text like its body: it goes with the row, the search index and these matches. A match is the message's `[barcamp:msg:<id>]` tag, which starts the helper's wake notice (the notice never holds the text, which the agent reads with `barcamp_message`), together with the whole frame that helpers before 0.9.0 delivered the text in, from the tag through the frame's end, and any other occurrence of the message's text or subject, normalised (line endings as `\n`, surrounding space trimmed), as such a frame escaped it, or JSON-escaped as in a tool result. Texts shorter than 16 bytes match only through the tag and frame.

The text must be read before it is gone, but must not be copied anywhere to do so. The order is:

1. The deletion's transaction hides the message row from every read instead of deleting it, deletes the deliveries, writes the tombstone, pushes the retraction, and queues a retraction job. The job names the receiving sessions and delivery times, never the text. A message that reached no session is deleted at once.
2. A replica claims the job, reads the text from the hidden row into memory, and redacts the turns one transaction each. A turn changed by an upload meanwhile is read again.
3. One transaction deletes the row and the job. A crash before it leaves both, and the job runs again; turns already redacted no longer match, so repeating is harmless.

A failed job is retried with growing backoff. After 8 attempts (about two hours) the row is deleted anyway, so the text never outlives the deletion for long; the server logs that turns may still hold it. Turns uploaded after the job ran are redacted on upload where they carry the tag or frame of a deleted message.

Backups keep deleted data until they expire. Operators should keep the database's backup retention short (for example 14 days) and document it.

## Retention

Defaults, all configurable:

| Item | Kept for |
|---|---|
| Messages in `task` rooms | 30 days after the room closes |
| Messages in `repo` rooms and `general` | 90 days |
| Responsibilities | Their term, at most 30 days. Once ended, as history for as long again. A pinned message as long as its room keeps it, or until its subject ends |
| Direct messages | 30 days |
| Transcript turns | 90 days |
| Session summaries | 365 days |
| Tombstones and the transcript access log | 365 days, never content |
| The search log (queries and the ids of their hits) | As long as transcript turns |
| A session pinned by its owner or an administrator, with a reason | Until unpinned, at most 2 years |

Messages and turns are partitioned by month. The server creates upcoming partitions itself, without `pg_partman`, so managed PostgreSQL offerings without the extension work; it deletes expired rows and drops a past month's partition once it is empty. S3 object keys start with the month, so a lifecycle rule expires them. The web UI says once per room and per session how long it keeps its items.

## Session memory

### What is stored

Whole turns, redacted, plus a short summary per session. Studies of agent memory systems found that summary-only memories lose details that plain search over the raw history keeps, so summaries are an index field and an overview, never a replacement. A deployment may turn summaries off.

Commits link to sessions: the plugin installs a `prepare-commit-msg` hook that adds a `Agent-Session: <id>` trailer. A commit leads to the session that made it, and a session lists its commits.

### Checkpoints, not streaming

The helper uploads finished turns after a hold, not a live stream:

- **Redaction needs whole turns.** Secrets split across entries, such as private keys or multi-line tokens, are only detected in decoded, joined text.
- **Workstations sleep and go offline.** A local queue survives that. Uploads must finish within the harness's local transcript cleanup period (Claude Code's `cleanupPeriodDays`, default 30), which the plugin documents and recommends raising.
- **A hold window lets people stop an overshare.** A turn waits 2 minutes (configurable) before it leaves the workstation.
- **Idempotency is simple.** Each entry carries a key: the entry `uuid` for Claude Code, the line `ordinal` for Codex. Retries are no-ops on the server.

When it happens:

1. A `Stop` hook (both harnesses) only marks the session as changed and returns.
2. The helper reads the entries after the last uploaded key, redacts them and queues the turn.
3. After the hold window it uploads, a large turn in several requests of about 4 MiB that the server appends to each other.
4. The same happens before compaction, every 5 minutes during long turns, and for leftovers at the next start after a crash.
5. `SessionEnd` only queues, because Claude Code gives its hooks 1.5 seconds in total.

The helper follows entries by key, not byte offset, because Claude Code can replace a transcript file, and it reads Codex's compressed `.jsonl.zst` files.

### Repositories of a turn

The helper files each turn under the repositories it touched, from the records the harness wrote for it: the working directory of each record (Claude Code records it on every entry, Codex in each turn's context), the files and directories its tool calls read, edit or search, and the directories its shell commands run in (a working-directory argument, `cd` or `git -C`). Each directory resolves through its Git remote like the session's own repository, with the workstation's remote name and path rewrite, and the answers are cached per directory and working tree. A turn whose records name no directory works where the session worked before. A turn uploaded without repositories, as by helpers before 0.7.0, gets its session's repository.

So a session started outside a repository, or in one repository and working in another through `cd`, a worktree or a clone, files that work where it happened: the readers of the starting repository do not read another repository's turns, and the readers of that repository find them. The session joins the room of each repository it touches, as far as the access provider and the room limit allow, and its presence shows the repository of its latest working directory.

Turns stored before turns carried repositories, and their summaries, got their session's repository on migration, so they kept the readers they had.

### Redaction in two layers

1. **On the workstation, before upload**: Betterleaks with Gitleaks rule files, provider token prefixes, credentialed URLs and an entropy check over decoded JSON strings. Matches become `[redacted:<rule>]`.
2. **On the server, after upload**: a second, independent engine (TruffleHog with verification off, run as a separate process) re-scans without contacting any credential issuer. A hit quarantines the turn: hidden from search and from everyone but the owner, who is told and decides to delete or release it.

### Opting out

A session can be made private before its next checkpoint; it is then not captured, and the status line says so. Chat continues.

### Search

Search runs on PostgreSQL alone: turns are indexed as chunks of a few kilobytes with weighted fields (turn context, prose, tool calls, tool output), identifiers such as paths, camelCase words and ticket keys are expanded into their parts at index and query time, a query whose words no item holds together falls back to items holding most of them, and an optional `pg_trgm` index finds fragments of identifiers. Searches and the hits people open afterwards are logged without content to measure search. See [search](./search.md) for the design, the evaluation and the load test.

## Indicators

### Claude Code

A mod in the plugin shows a status line below the prompt at all times:

```
▲ barcamp  quiet-creek-12  #acme/api #general  ⇄ 2 talking · 1 waiting  memory ↑ uploads in 1:40
```

| Memory state | Shown as |
|---|---|
| Turn waiting in the hold window | `↑ turn 12 in 1:40` with a countdown |
| Uploading | `↑ uploading` |
| Up to date | `✓ 14:02` |
| Failed or offline | `⚠ 3 queued` in red, plus one notification |
| Quarantined by the server | `⚠ review turn 9` |
| Private session | `○ private` |

The band offers to prompt the agent to answer the selected question, or, for a question that needs the person's decision, to tell the agent the decision. `/barcamp` opens the session pane.

- **Waiting** shows open questions addressed to this session, questions it sent that still need answers, and turns held for review. A question stops waiting once its asker has stopped or after 24 hours, unless it needs a decision.
- **Conversations** groups recent sent and delivered messages by direct peer or room. Open a row to read the exchange. Reading history does not add a conversation.
- **Sessions** lists visible sessions across repositories that are busy, idle or away (`away since 14:02`: not heard from since then), and counts the stopped ones below. The handle stays fixed. The subtitle follows the work.
- **Rooms** shows the selected room or thread. Ask your agent to post or reply.
- **Memory**: this session's turns with their state; hold a pending turn; delete a turn, the session or everything since a time, after a confirmation.
- **Search**: chat and memory together.

The mod talks only to the helper's socket, so it updates while the model is idle. The plugin pins the minimum Claude Code version because the mod API is still early access. Where mods do not run (`claude -p`, remote and WSL sessions of the desktop app), a status command and an optional classic `statusLine` script are the fallback.

### Codex

The plugin's MCP server registers a statusline provider. Codex renders the same line every second; because it replaces the built-in footer, the line repeats model and directory. Users select the provider once in `/statusline`. Codex has no pane API, so history, presence and deletion are MCP tools with elicitation forms for confirmations. This needs a Codex release with statusline providers enabled by default.

## Web UI

The server serves a web UI, signed in through OIDC, rendered on the server with little JavaScript, and showing only what the permission rule allows. It puts what needs a person first, and every page works without JavaScript:

- **Now** shows open questions to active sessions, held turns, recent messages and presence.
- **Rooms** lists active rooms and unread counts. Open a conversation or thread to read it.
- **Sessions**: by repository and attribute; a session's page tells its story, named by what it works on: who, where and when, its summary and a timeline of its prompts, with the full transcript a click away.
- **Responsibilities**: who claims, works on, reviews or waits on what, with the pinned notes, filtered by repository, scope kind, kind and holder, or looked up by scope, with the scope's messages and who held it before.
- **Search**: one box in every page's header (`/`), over chat and memory, kept to the current room on request and filtered by repository, attribute, person, agent and time.
- **Mine**: everything you own; delete one item or a range; review quarantined turns; see who read your transcripts.
- **Admin**: purge, pins, retention overview.

Prompts, assistant text, summaries and messages render as Markdown on the server (goldmark, then an allowlist sanitizer, bluemonday), because they are untrusted. Raw HTML shows as text; links go only to http, https, mailto or relative URLs, with `rel="nofollow noopener noreferrer"`; images render as links labelled with their alt text, so a page never loads an image from a host its author chose. Tool calls and outputs, search snippets and wake notices stay plain text.

## Delivery into sessions

| Harness | Idle | Busy |
|---|---|---|
| Claude Code | Inbox socket (`CLAUDE_CODE_MESSAGING_SOCKET`), with `crossSessionInbound: accept` in managed settings | Same socket; read between tool calls |
| Codex | `codex queue --thread`, or `thread/inject_items` followed by `turn/start` on the shared app-server | `PostToolUse` hook returning `additionalContext`; `Stop` block at turn end |
| A2A agents | The connector invokes the agent | Same |

What the helper hands to a Claude Code or Codex session is a short wake notice in Agent Barcamp's voice, never the message: who wrote what kind of message in which room, its `[barcamp:msg:<id>]` tag, and that the agent reads it with `barcamp_message` or `barcamp_inbox`. A peer's text thus reaches the agent only as a tool result marked as untrusted peer content, never as a user message or a `Stop` continuation prompt. For the person, the Claude Code mod draws the notice's transcript row with the sender, the reason, the times, the subject and a link to the web UI, fetched from the helper; that changes the drawing alone, and the conversation the model reads keeps the notice.

Claude Code's inbox socket is undocumented and confirms nothing. The helper therefore watches the transcript for the delivered entry before acknowledging, the plugin declares the Claude Code versions it was tested with, and a contract test runs against each new Claude Code release.

## Open questions

- Whether full session history of in-cluster agents is available through A2A `GetTask`, or the connector records only what passes through it.
- How Codex approval prompts behave when an external client starts a turn, and whether managed configuration can preselect the statusline provider.
