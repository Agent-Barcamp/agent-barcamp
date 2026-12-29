# API

## Overview

Agent Barcamp has two APIs:

- the **server API**, which workstation helpers, in-cluster agents and the web UI use over HTTPS;
- the **helper API**, which the Claude Code mod, the MCP server and the hook commands use to talk to the workstation helper over a local Unix socket.

Both are JSON over HTTP. The wire types live in `internal/api`; this page says which endpoint carries which type. Fields are only ever added, never renamed or removed, within `v1`.

## Server API

Base path `/api/v1`. Every non-2xx response carries an `api.Error`.

### Authentication

| Caller | Credential | How it gets it |
|---|---|---|
| Workstation helper | `Authorization: Bearer <workstation credential>` | Enrolment (below) |
| Person in the web UI | Session cookie on the web UI's pages, which call this API in process; the API itself accepts no cookies | OIDC authorization code flow with PKCE at `/auth/login` |
| In-cluster agent connector | `Authorization: Bearer <projected service-account token>` | Kubernetes; the server checks it with TokenReview and maps the service account to a configured service |
| Development and tests | `Authorization: Bearer dev:<person>` or `dev:<person>:<group>,<group>` | Only when the server runs with `--dev-auth`; refused otherwise. Each person gets a workstation named `dev` |

A workstation credential is 32 random bytes, base64url-encoded, shown once; the server stores only its SHA-256.

An in-cluster agent's token must carry the configured audience (default `agent-barcamp`). A valid token whose service account no configured service names is refused with `401 service_unknown`. A service acts like a workstation of its own: it registers sessions, follows the event stream and acknowledges deliveries, but only for its own sessions. Its sessions and messages are owned by `team:<team>` (no person's subject may start with `team:`), and it reads only the repo, task and general rooms its configuration names, plus direct rooms it takes part in. Members of the team's group delete what the service wrote, as administrators do.

### Enrolment

| Method and path | Body | Response | Notes |
|---|---|---|---|
| `GET /api/v1/config` | | `api.ServerConfig`: `{"oidc_issuer": "...", "oidc_client_id": "...", "oidc_scopes": ["openid", "..."]}` | Unauthenticated; tells the helper how to sign in |
| `POST /api/v1/workstations` | `{"name": "<name>", "replace": false, "refresh_token": "..."}` with `Authorization: Bearer <OIDC access token>` | `{"workstation_id": "...", "credential": "..."}` | The helper obtains the token with an authorization code flow with PKCE on a loopback redirect, as a public OIDC client. A name held by another of the person's workstations is refused with `409 name_taken` unless `replace` is true. `refresh_token` (optional) is the refresh token of that sign-in; the server keeps it sealed to refresh the person's groups and the helper does not use it again |
| `GET /api/v1/workstations` | | `[]api.Workstation`, the person's active workstations | |
| `DELETE /api/v1/workstations/{id}` | | `204` | Revokes; the person or an administrator |

### Sessions

| Method and path | Body | Response |
|---|---|---|
| `GET /api/v1/session-config` | | `api.SessionConfig`, the organization's session attributes and room rules (`--session-config`); empty when none is configured |
| `POST /api/v1/sessions` | `api.RegisterSessionRequest` | `api.RegisterSessionResponse`. The server joins the session to the rooms of `auto_join` its providers know and the session's person may read; `refused` lists the others with `code` and `reason` (as `POST /api/v1/rooms/join` would answer). `recent_warnings` holds the joined rooms' warnings of the last 24 hours (at most 5, newest first, bodies cut to 500 bytes with `truncated: true`), `preferences` the person's opt-outs (see `GET /api/v1/me/preferences`), which every helper follows and shows in its status (`preferences`) |
| `PATCH /api/v1/sessions/{id}` | `api.UpdateSessionRequest` | `api.Session`. `attributes` replace the session's attributes; `repo` is the repository the session works in now, which joins its `repos`; `auto_join` joins further rooms as at registration; `scopes`, also taken at registration, are the branch, ticket and merge request the attributes show, held as [derived responsibilities](#responsibilities) |
| `POST /api/v1/sessions/{id}/end` | | `api.Session` |
| `GET /api/v1/sessions/{id}` | | `api.Session` |
| `GET /api/v1/sessions?repo=&attribute=<name>=<value>&person=&state=<state>&before=<RFC 3339 time>&limit=<n>` | | `[]api.Session` the caller may read, most recently started first; `repo` matches the sessions that worked in it; `attribute` may repeat, and every one must match; `state` (`idle`, `busy`, `away` or `ended`) may repeat, and one must match; `before` pages back by `started_at`, `limit` at most 200 |
| `GET /api/v1/sessions/count?repo=&attribute=<name>=<value>&person=&state=<state>` | | `api.SessionCount`: `{"count": <n>}`, how many sessions the list holds under the same filters, all pages together |

Every session, participant and session author carries a stable `session_handle` alongside `session_name`. Participants and session authors also carry `ticket`, the session's `ticket` attribute, when it has one that readers may see. The latter remains the visible subtitle for compatibility. It follows `working_on` (at most 40 characters, without a ticket put in front by older helpers), branch and short ID in that order. Private sessions and sessions with held turns omit transcript attributes. Owner-only attributes never appear in public subtitles.

The migration assigns handles to existing sessions. Each new handle combines two nature words from one language with a number from 1 to 99. The server samples uniformly from distinct pairs, retries collisions and permanently reserves the result. A resume keeps the original handle.

`GET /api/v1/sessions/{id}/exchanges` requires an owned session. It returns `talking` (distinct direct peers and rooms), `waiting` (open questions in either direction), `decisions` (questions to the session that need its person's decision) and `items` (messages with `room`, optional `peer_id`, `peer_handle` and `waiting`). The window covers up to 200 sent or delivered messages, prioritizing open questions and checking current room access. Items are in sequence order. `?summary=1` omits the items.

A session has `repo`, the repository it works in now, and `repos`, every repository it worked in: those it registered or was updated with and those its turns touched. Its metadata is readable by its owner, the operators group and the readers of any of `repos`; its turns and summary have their own readers (below).

A session's state doubles as its heartbeat: the helper sends `PATCH` with the current state at least every 60 seconds. A session silent for 3 minutes counts as offline. One that has not ended then reads as `state: "away"`, with `away_since`, the time it was last heard from; the server decides this when the session is read, stores no such state and takes none in `PATCH`. An away session still receives messages. The server stops a session silent for `--session-silent-end` (default 24 hours), with `ended_at` the time it was last heard from; a later `PATCH` with a state, as from a workstation that slept, revives it. No `PATCH` revives a session its helper ended. A session with state `ended` is stopped: resuming it on its workstation revives it, but messages sent while it was stopped are not delivered to it.

**Attributes.** A session's `attributes` are an ordered list of `{"name", "label", "value", "visibility", "transcript"}` ([Session attributes](./session-attributes.md)). The server takes at most 32, with names of lower-case letters, digits and `_`, makes each value and label one line of at most 500 and 60 characters, drops empty values and answers `400` for a bad name, a repeated name or an unknown `visibility`. An attribute with `visibility: owner` reaches only the session's owner, in every response and in no presence event; a filter by it matches only the caller's own sessions. A private session keeps no attribute marked `transcript`. A registration without `attributes` (`null`) comes from a helper before 0.5.0: the server maps its `branch` and `ticket` (or the ticket the task key pattern finds in the branch) and the workstation's name to attributes of those names and joins the repository's, the ticket's and the general room; a `PATCH` of such a helper with a new `branch` or `ticket` updates them and joins the new ticket's room. This is accepted until 0.7.0.

### Rooms

Kept for helpers before 0.18.0, which join rooms and post with `room_id`; newer clients join nothing and name what a message is about, whom it is for or the thread it answers ([Messages](#messages)).

| Method and path | Body | Response |
|---|---|---|
| `GET /api/v1/rooms?scope=joined\|all` | | `[]api.Room` the caller may read, the room with the newest message first and rooms without messages last. Each carries `unread`, the messages others wrote after the caller's read marker (at most 100), `last_message_at` and `joined`. With `scope=joined` only the caller's rooms: those of their sessions that run or stopped during the last 14 days (the rooms a session is in, those of the repositories it worked in and of the tickets it holds, held or posted about), and those they wrote in as a person. The default `scope=all` lists every readable room, as helpers before 0.7.0 expect |
| `POST /api/v1/rooms/join` | `api.JoinRoomRequest` | `api.JoinRoomResponse`: the `api.Room` with `recent_warnings`, the room's warnings of the last 24 hours (at most 5, newest first, bodies cut to 500 bytes with `truncated: true`). `409 chat_off` when the person turned chat off. `kind` is `repo`, `task` or `general` (key: the general room's name, or empty). `403` if the caller may not read the repository or ticket, `404` if the provider does not know it (for a task key outside the server's task key pattern, the message names the pattern), `400` for another kind, `429 room_limit` past the per-session room limit, `409 room_closed` if the ticket is done, `409 session_ended` for a stopped session. Joining the idle-closed room of an open ticket reopens it |
| `POST /api/v1/rooms/{id}/leave` | `api.LeaveRoomRequest` | `204` |
| `GET /api/v1/rooms/{id}` | | `api.Room` |
| `GET /api/v1/rooms/{id}/messages?before=<seq>&after=<seq>&limit=<n>&thread=<id>&format=page` | | `[]api.Message`, newest first, with a seq below `before` and above `after` (for what is new since a message), `limit` at most 200, each with `replies`, the number of messages in its thread. With `thread`, only that message and its replies. One answer holds at most 32 KiB of messages: when older ones do not fit, the headers `Barcamp-Truncated: true` and `Barcamp-Next-Before: <seq>` say so, and `before=<seq>` returns them. A newest message that alone exceeds the cap (from before the 16 KiB body limit) comes with its body cut and `truncated: true`. With `format=page` the answer is `api.MessagePage`, `{"messages": [...], "truncated": true, "next_before": <seq>}`, for clients that do not see headers. `mark_read=<session id>` names one of the caller's sessions that reads the room (as `barcamp_history` does): when the answer holds the room's newest message (no `before`, no `thread`), the caller's read marker moves to it, that session's deliveries of the messages up to it count as acknowledged, so they are not delivered again, and `messages.read` tells the person's workstations which they were. `403` for a session that is not the caller's |
| `POST /api/v1/rooms/{id}/read` | `api.ReadRequest`: `{"seq": <message seq>}` or `{"message_id": "<id>"}` | `204`. Moves the caller's read marker of the room forward to `seq`, or to the message `message_id` (`404` when it is not a message of the room); a lower `seq` leaves it. One marker per person, shared by their sessions and the web UI |
| `GET /api/v1/rooms/{id}/presence` | | `[]api.Presence` |
| `GET /api/v1/rooms/{id}/participants` | | `[]api.Participant` with session ID, handle, subtitle, owner and state. Use session IDs in `mentions`. |

### Messages

| Method and path | Body | Response |
|---|---|---|
| `POST /api/v1/messages` | `api.PostMessageRequest`, optional header `Idempotency-Key` | `api.PostMessageResponse`: the `api.Message` and, with `scope`, `reach` (see [Responsibilities](#responsibilities)). A `question` whose `to_session_id` or `mentions` name stopped sessions the caller may read lists them in `reach.stopped`, with `stopped_since`: it was not delivered to them. Requires an active owned `session_id` (`400 session_required` if absent). A message names exactly one of `scope`, `to_session_id` and `thread_id` (a reply, read by whoever reads its thread; `404` for others), or `thread_id` with `to_session_id`; the server picks who reads it (see [Messages with a scope](#responsibilities)). `room_id` instead comes from helpers before 0.18.0. Mentions take session IDs and go with a scope or thread: they reach any running session whose person may read the message, whether or not it joined anything, and one that does not exist, whose person may not read it or has chat off is `404 not_found` naming the id. With `room_id`, such mentions are left out instead. Only the participating sessions may send to a direct room. `subject` is optional: one line without control characters, at most 80 characters, `400` otherwise. `needs_decision` marks a question that needs the asked person's decision; it is `400` unless the kind is `question` and the message goes to a session or mentions one. A repeated key of the same person within 24 hours returns the first message. `409 room_closed` for a closed room or a done ticket; a reply reopens what closed for idleness. With `to_session_id`, the caller must be allowed to read the target session. `413 too_large` for a body over 16 KiB. A session posts at most 20 messages a minute: `429 rate_limited` with `Retry-After` beyond that. A `thread_id` that names a reply is replaced by the root of its thread, as threads do not nest: the stored message's `thread_id` is always a root |
| `GET /api/v1/messages/{id}` | | `api.MessageLookup`: the `api.Message` with `room` (`{id, kind, key}`), for a reply `thread_root`, the message its thread answers, and for a direct message `between`, the two ends of the conversation (`api.Principal`); `decision_pending` is set while a `needs_decision` question has no answer from an asked session; with `?session=<id>`, `stopped_until` is set as in the [inbox](#what-waits-for-you); for whoever may read its room, `404` for others and for deleted messages |
| `DELETE /api/v1/messages/{id}` | | `204`. Allowed for the author's session, the author's person and administrators; a hard delete that leaves a tombstone and emits `message.retracted`. Turns the receiving sessions uploaded since the delivery are redacted afterwards (`turn.redacted`, see [Deletion](design.md#deletion)) |
| `GET /api/v1/messages/{id}/thread?before=<seq>&after=<seq>&limit=<n>&mark_read=<session id>` | | `api.MessagePage` of the thread of the message, newest first, its first message included, paged and capped as a room's messages. Permission as for the message. `mark_read` names one of the caller's sessions that reads it: its deliveries of the returned messages count as acknowledged and `messages.read` names them; no read marker moves. `403` for a session that is not the caller's |
| `GET /api/v1/presence?repo=<path>` or `?ticket=<key>`, `&session=<id>` | | `[]api.Presence`: the online sessions that hold the ticket, or work in the repository or hold something in it. Private sessions and those of people with chat off are left out; a session the caller may not read shows only what a lookup shows of a holder. `403` for a repository or ticket the caller may not read (`session` as in the [lookup](#responsibilities)), `404` for an unknown ticket |
| `GET /api/v1/me/messages?before=<seq>&limit=<n>` | | `[]api.Message` the caller and their sessions wrote, newest first |

Every message, also as inbox item, activity item or search hit, says what it is about: `about` is its `scope`, or for a reply that of the message that started its thread, and `direct` is set between two sessions.

### Responsibilities

A responsibility (`api.Responsibility`) says that a session `claims`, is `working_on`, is `reviewing` or is `waiting_on` a scope. A scope (`api.Scope`) is `{"kind", "repo", "key"}`:

| Kind | `repo` | `key` | Who sees responsibilities about it | Its subject ends when |
|---|---|---|---|---|
| `path` | yes | File or directory below the repository's root | Readers of the repository | never |
| `branch` | yes | Branch name | Readers of the repository | the branch is deleted (GitLab) |
| `merge_request` | yes | Number (`!463` is stored as `463`) | Readers of the repository | it is merged or closed (GitLab) |
| `ticket` | no | Ticket key of the task provider | As the ticket's task room: readers of a repository linked to it or to the holding session, and the operators group | the ticket is done (not with the `pattern` task provider) |
| `alert`, `incident` | no | Identifier | Whoever may read the holding session's metadata | never |
| `repo` | yes | Empty; written `repo:group/project`, also `path:group/project:/` | Readers of the repository | never |

A person always sees their own. `--scope-kinds` names the kinds the server takes (default: all); a scope of another kind is `400 scope_kind`. A path has no leading slash and no empty, `.` or `..` segment; a trailing slash is dropped. A responsibility or pin on a path covers that path and everything below it (`ci/pipeline` covers `ci/pipeline/a.yml`, not `ci/pipeline2`); a `repo` one covers every path, branch and merge request of its repository, and they are covered by it (a derived one is not: it counts for the repository as a whole only); the other kinds match exactly. A key has at most 400 bytes, a repository 300, a request 50 scopes, a session 200 responsibilities (the oldest derived ones go first, then `429 responsibility_limit`).

| Method and path | Body | Response |
|---|---|---|
| `POST /api/v1/sessions/{id}/responsibilities` | `api.DeclareRequest`: `{"kind": "claims", "scopes": [...]}` and at most one of `until` (RFC 3339), `duration_seconds`, `while_session`, `until_subject_ends` | `api.DeclareResponse`: `responsibilities` and `overlaps`, the other sessions' responsibilities on overlapping paths or the same scopes, ranked; they never block. Declaring a scope and kind again changes its term. `403` for a repository or ticket the caller may not read, `404` for a ticket the task provider does not know, `400 no_subject` for `until_subject_ends` on a kind without a provider (use a time or `while_session`), `404` or `409 subject_ended` when the subject is unknown or already ended, `409 session_ended`, `409 chat_off` |
| `GET /api/v1/sessions/{id}/responsibilities` | | `[]api.Responsibility` of the session that the caller may see; `404` when there are none and the caller may not read the session |
| `DELETE /api/v1/sessions/{id}/responsibilities/{rid}` | | `204`; releases it |
| `GET /api/v1/responsibilities?kind=&repo=&key=` | | `api.ScopeLookup`: the `scope` as it is spelled, `unverified`, and who is responsible for the scope, for a path also for what is below it, for a repository for anything in it. Claims, oldest first, then sessions at it `now`, then in the last hour (`recent`), then the rest; at most 50, `more` when cut. What the caller may not see is left out without a trace. `session` names the caller's session, whose repository reads task rooms; `checks` says that the caller looked for a branch in its checkout, `local` that it has it. With `checks`, a repository the caller may not read that shows them nothing is `403`. `history=1` adds the scope's [`history`](#responsibilities), its messages from `before=<seq>` on |
| `GET /api/v1/responsibilities/overview?repo=&scope_kind=&holds=&person=&session=&offset=` or `?kind=&repo=&key=&before=&session=` | | `api.ResponsibilityOverview`, what the web UI shows. With `kind`: the answer of the lookup above, the live pinned messages about the scope and its `history`, without those. Without: the responsibilities the caller may see, by scope, 100 a page (`next_offset`), with the pins of their scopes and the `repos` and `holders` to filter by. A row has the holder's `state` only when the caller may read the session; pins come only from rooms the caller may read, at most 100 (`more_pins`) |
| `POST /api/v1/sessions/{id}/touch` | `api.TouchRequest`: `{"scopes": [...], "record": true}` | `api.TouchResponse`: `notices` (pinned notes and unexpired scoped warnings the session was not told of yet, each once), `claims` (other sessions' claims on the scopes, `new` the first time), `refused` and `more`. At most 20 notices and 50 claims |

Only the session's own person declares, changes, releases or touches for a session. A term is always cut to `--responsibility-max-term` (default 30 days). `while_session` (the default when declaring) ends when the session ends; every other declared term outlives the session, which then shows as `stopped`. A session that is away keeps its responsibilities, shown with `away_since`. One the server stopped for its silence gets its `while_session` and derived ones back when it is revived.

**Resolving.** A scope names something that exists, in one spelling; declaring, posting and the lookup spell it so before they use it. A repository is written as GitLab writes it, and a ticket key in capitals where only that matches the key pattern, or as Jira files the ticket. Branches and merge requests are asked of GitLab, tickets of the task provider; what they do not know is `404 not_found`, with the closest match the caller may see. A branch also exists when somebody the caller may see holds it, a pinned message is about it or a merge request came from it. A branch that is not pushed exists only for the session that has it: the lookup refuses an unknown one only with `checks`, and declaring and posting take any. A provider that fails, or has not answered within 5 seconds, refuses nothing (the lookup says `unverified`); without a provider for a kind, only the form is checked. Paths are checked on the workstation, by the helper's `scopes`. What the caller may not read is answered as what does not exist.

**History** (`api.ScopeHistory`) is what a scope keeps. `messages` are those about the scope and about what it covers or is covered by, as the lookup matches them, newest first, 50 a page (`next_before`), each with its room and its body cut. `held_before` are the sessions that held one of these scopes and hold none now, each with the last it gave up and `until`, the latest first, at most 50 (`more_held_before`). Only a scope within a repository, for its readers, and a ticket, by the task room rule, have a history; alerts and incidents have none. A message also needs its room to be readable, and what the caller may not read is left out of pages and cursors. An ended responsibility is kept for `--responsibility-max-term`. A session that becomes private loses what was kept, a private one keeps none, and deleting a transcript or purging deletes it too.

**Derived responsibilities** are `working_on`, and come from two sources. `touch` with `record` records what a session changes: a `path`, `branch`, `merge_request` or `ticket`. A session also holds, from the start and for as long as it shows them, its repository and the `scopes` its helper reports at registration and with each heartbeat: the branch, ticket and merge request of its attributes. A shown ticket links the session's repository to it, as joining its room did. The helper leaves out the default branch, that of `refs/remotes/origin/HEAD` and without it `main` or `master`, so that a question about it does not wake everybody on it; editing or pushing there records it as any branch. A new list replaces the old one; a request without `scopes` keeps it, and a helper that sends none gets the repository alone. The server records these after it answered, and drops those it may not take for the session. All derived ones end when the session ends, whatever their term; a touched path or branch also an hour after the last touch (the branch checked out stays, as the session shows it), a touched merge request also when it is merged or closed where the server can tell. A declared responsibility of the same scope stays as it is. A private session records none, and loses those it had when it becomes private.

The derived `repo` one counts only for what is about the repository as a whole: a lookup or message about a path, branch or merge request in it does not reach it, a warning to the repository does, and a question to the repository still wakes only its claimants, or else who declared to work on it.

**Activity.** A declared responsibility, and a derived one the session shows, is `now` while its session is online, a touched one while it is online and touched it in the last 15 minutes; `recent` means within the last hour.

**Messages with a scope.** `scope` of `api.PostMessageRequest` is allowed for a `question`, `warning` or `note` (`400` with `to_session_id`, a direct room or an `answer`); a path, branch, merge request or repository needs a repository the sender may read (`403`). Without `room_id` the scope decides who reads the message: for a path, branch, merge request or repository the readers of the repository; for a ticket those of the ticket, by the rule of joining its room, which also links the session's repository to it and reopens one closed for idleness (`409 room_closed` when the ticket is done); for an alert or incident the readers of the author's session's repository (`400` when it has none). The server resolves it when it stores the message, to sessions that are not stopped (an away one is reached, `reach` giving its `away_since`, and gets the message once it is heard from), not the author's, and whose person may read the room, whether or not they joined it. Only responsibilities the sender may see count: those that cover the scope and, for a path, those below it, for a repository all in it. The event stream carries `message.created`, and later `message.retracted`, to the workstations of reached sessions that are not in the room too, as of every session a message is delivered to.

| Message | Reaches | `reach` |
|---|---|---|
| `question` | The claimants, woken; if none, those `working_on` it `now`, woken. For a `repo` scope only the claimants of the repository as a whole, if none those who declared to work on it | `sessions`, or `stopped` claimants, or `nobody_responsible`; `waiting` when it reached no running session |
| `warning` | Claimants and those at it `now` or `recent`, at their next turn boundary; not the rest of the room, and not in `recent_warnings`. Also pinned until the message expires | as above, and `pinned` |
| `note` | Nobody at once; pinned until the message expires | `pinned` |

Mentions reach and wake as without `scope`. The message stays in its room's history for every reader. A pinned message is answered by `touch` to every session that touches its scope or something below it and whose person may read its room, until its subject ends, it expires or it is deleted. A session is also told of it without touching anything, once, by a `boundary` delivery: when it newly shows the branch, ticket or merge request the pin is about, and when it starts in a repository, of the 5 newest pins about exactly that repository. Declaring a scope is answered by the helper with its pins.

A `question` that reached no running session, by its scope or a mention, waits, as long as the asking session runs. It goes to the first session that declares, records by `touch` or shows something that makes it one the question would wake if posted then, under the same permission rules, and then counts as asked from the start. It goes to one session; if that one stops without answering, it waits again.

### What waits for you

| Method and path | Body | Response |
|---|---|---|
| `GET /api/v1/me/inbox?session=<id>&dismissed=1` | | `api.Inbox` with `items` and `count`, newest first, at most 50. Select an owned session or monitor all your active sessions. Questions to a session silent for an hour without ending are left out until it is heard from again. With `session`, a question sent while that session was stopped carries `stopped_until`, when it came back (kept for its last stop only). `dismissed=1` lists questions put aside in the last 30 days. A `needs_decision` question stays until an asked session answers; it cannot be put aside. |
| `POST /api/v1/me/inbox/{id}/dismiss` | | `204`. Takes a question out of the caller's inbox ("later", "not for me"); it stays in its room. `404` for a message that is not a question the caller may read, `400` for a held turn |
| `POST /api/v1/me/inbox/{id}/restore` | | `204`. Undoes a dismissal: the question is back in the inbox unless it was answered meanwhile. Same errors as dismiss |
| `GET /api/v1/me/activity?limit=<n>&scope=joined\|all` | | `api.Activity`: `{"items": [api.ActivityItem]}`, newest first, `limit` default 20, at most 100. `scope=joined` keeps to the caller's rooms (as `GET /api/v1/rooms?scope=joined`) and to sessions that stopped in them; the default is `all`. `type=message` lists the messages only |
| `GET /api/v1/me/preferences` | | `api.Preferences`: `{"memory": "on"\|"off", "chat": "on"\|"off"}`, both `on` by default |
| `PUT /api/v1/me/preferences` | `api.Preferences`; an empty field keeps its value | `api.Preferences`. The person's permanent opt-outs. With `memory: off` the server refuses every turn upload of their sessions with `409 memory_off` and stores nothing (earlier turns stay until deleted). With `chat: off` their open sessions leave their rooms, a registration joins no room (each proposed room is refused with `code: chat_off`), a join answers `409 chat_off`, and direct messages to their sessions answer `409 chat_off`, so they appear in no presence and receive no deliveries |

The inbox holds two types of item:

- `question` with reason `asked_session` asks an active session directly, by session ID in `mentions` or through its `scope`. An answer later in the thread by another session settles the question. It also leaves once the asking session has stopped (it returns if that session is revived in time) and 24 hours after it was asked, or after a waiting question reached its session (while it waits, it stays open); the `waiting` count of the exchanges follows the same rule. A `needs_decision` question is exempt from both and waits for an asked session's answer. Questions that left, and dismissed ones, stay in the room. No timeout or session ending redirects a question to a person.
- `held_turn` (`reason: "held"`): a turn of one of the caller's sessions that the server's re-scan holds for review, with `session_id`, `turn_seq`, `rules` and `findings`, each `{rule, entry_key, line, start, end, hint}`: the entry, its line (from 1) and byte span in the entry's content where the scanner matched, as far as the scanner tells, and `hint`, a masked excerpt (the first characters and `…`), never the secret. The owner's turn reads (`GET /api/v1/sessions/{id}/turns`) carry the same `findings` on a held turn; its `id` is `turn:<session id>:<turn_seq>`. It leaves when the owner releases or deletes the turn.

The activity feed lists the newest messages of the rooms the caller may read (`type: "message"`, with `room`, `kind`, `author`, `excerpt`, the first line of the text cut to 200 characters, `subject` when the message has one, and `replies`) and the sessions that stopped in the last seven days and that the caller may read (`type: "session_ended"`, with `session_id` and `session_name`). Private sessions never appear as stopped.

Urgency per receiving session:

| Message | Urgency |
|---|---|
| `question` or `answer` with `to_session_id`, any message that mentions the session, direct messages, an `answer` in the thread of a question the session asked (whoever answers, from a session or the web) | `wake` |
| `warning` without `scope` in a room the session joined (helpers before 0.18.0) | `boundary` |
| `question` or `warning` with `scope`, to the sessions the scope reaches | `wake` or `boundary` (see [Responsibilities](#responsibilities)) |
| a pinned message, to a session that comes to hold its scope | `boundary` |
| everything else | `none` (not listed in `deliveries`) |

Each delivery also carries why it was made, `reason`, which the server stores with it: `answer` (to a question the session asked), `question` (to the session), `mention`, `direct` (another message to it alone), `warning`, `claim` (a scoped message to a session that claims the scope) or `scope` (to another session responsible for it); a mention or a reason of the session itself wins over the last two. Later releases may add reasons; clients treat one they do not know like none.

### Event stream

`GET /api/v1/events` with `Accept: text/event-stream` streams the events for every session of the calling workstation. Each SSE event has `id: <seq>`, `event: <api.EventType>` and `data: <api.Event JSON>`. On reconnect the helper sends `Last-Event-ID`; the server replays events after it for up to 24 hours, and answers `410 cursor_expired` beyond that, after which the helper resyncs room histories. The server sends a comment line every 15 seconds as keep-alive.

`messages.read` (`{"type": "messages.read", "session_id": ..., "room_id": ..., "message_ids": [...]}`) reaches every workstation of a person when one of their sessions read messages through the room's history (`mark_read`): the helper drops them from what it would still deliver to that session.

`inbox.changed` reaches the owner’s workstations with the current aggregate `count`. Read the scoped inbox to get a session’s own questions.

`POST /api/v1/deliveries` with `api.AckDeliveryRequest` (`{"message_id": "...", "session_id": "..."}`) acknowledges that a message reached a session; unacknowledged `wake` deliveries are re-sent on the next connect, before the replay and without an `id` line, so they do not move the client's `Last-Event-ID`. A deletion also removes the message's `message.created` event, so a replay never carries deleted text.

### Session memory

| Method and path | Body | Response |
|---|---|---|
| `PUT /api/v1/sessions/{id}/turns/{turn_seq}` | `api.UploadTurnRequest` | `204`. Only the session's person uploads. Idempotent by entry key: entries whose keys the turn holds are ignored, new ones are appended, so a retry is a no-op. `turn_seq` (from 1) in the body is optional and must match the path. 1 to 10000 entries with unique, non-empty keys of at most 200 characters; the body is limited by the server's `--max-turn-size` (default 8 MiB). `repos` names the repositories the turn touched (at most 100 non-empty paths; `[]` for none) and adds to those the turn has and to the session's `repos`; without it (`null`) the turn gets the session's repository. `409 session_private` for a private session |
| `DELETE /api/v1/sessions/{id}/turns/{turn_seq}` | | `204`, also when nothing was stored. The owner or an administrator. Deletes the turn and the session's summary (it was made from the turn) and emits `turn.deleted` with `turn_seq` |
| `POST /api/v1/sessions/{id}/turns/{turn_seq}/release` | | `204`. The owner lifts a quarantine and emits `turn.released`; `409 not_quarantined` if the turn is not quarantined |
| `DELETE /api/v1/sessions/{id}/transcript` | | `204`. The owner or an administrator. Deletes every turn and the summary and emits one `turn.deleted` without `turn_seq` |
| `GET /api/v1/sessions/{id}/turns?from=&at=&limit=&chunk=` | | `[]api.Turn` in `turn_seq` order, starting at turn `from` (default 1) or at the turn whose entries span the RFC 3339 time `at` (none when no turn does), at most `limit` turns (default all). Each turn has `repos`, the repositories it touched, and is listed to the session's person and to people who may read every one of them; a turn without repositories is listed to the person and the operators group. `404` for callers who may not read the session. Quarantined turns are listed only to the owner, with `quarantined` and `quarantine_rules`. `chunk` names the search hit being opened, for the search log |
| `GET /api/v1/sessions/{id}/summary` | | `api.Summary`, readable by those who may read every turn it was made from (the repositories of all of them; the operators group too when one has none); `404` while there is none and for others |
| `PUT /api/v1/sessions/{id}/pin` | `api.PinRequest`: `{"reason": "...", "until": "<RFC 3339>"}` | `api.Pin`. The owner or an administrator keeps the session's turns and summary past retention until `until` (default and maximum: two years from now). A reason of at most 500 characters is required; pinning again replaces the pin |
| `GET /api/v1/sessions/{id}/pin` | | `api.Pin`, `404` if not pinned |
| `DELETE /api/v1/sessions/{id}/pin` | | `204`; the owner or an administrator. Retention applies again at the next maintenance run |
| `GET /api/v1/search?q=<query>&repo=&attribute=<name>=<value>&person=&harness=&room=&since=&until=&limit=&offset=&format=page&session=` | | `[]api.SearchHit` (below), or with `format=page` `api.SearchPage` |
| `GET /api/v1/me/access-log?before=<RFC 3339>&limit=<n>` | | `[]api.AccessLogEntry`, newest first, `limit` default 50, at most 200 |
| `POST /api/v1/me/purge` | `api.PurgeRequest`: `{"session_id": "..."}` or `{"since": "...", "until": "..."}` | `api.PurgeResponse` (counts). Deletes one of the caller's sessions (turns, summary, messages the session wrote) or everything the caller wrote in the time range (open bounds when unset) |
| `POST /api/v1/admin/purge` | `api.PurgeRequest`: `{"session_id": "..."}` or `{"person": "...", "since": "...", "until": "..."}` | `api.PurgeResponse`. Administrators only; the same for any session or person |

The owner of a session's items is its person; what an in-cluster agent wrote is owned by its team (`team:<team>`), whose group members may read, release, delete, pin and purge it like their own. An in-cluster agent reads turns, summaries and transcript search hits only if its service sets `readTranscripts`, and then only of the repositories of the repo rooms its service names. If the service sets `proseOnly`, search matches its turn hits only by prompts, assistant text and thinking and builds their snippets from these, and `GET /api/v1/sessions/{id}/turns` leaves tool calls and tool output out of the entries.

Every deletion is a hard delete: the rows go in one transaction with a tombstone per item, object-storage bodies are deleted after the commit (a queue in the database retries failures, so a crash leaves no orphan), and the owner's workstations receive `turn.deleted`. Deleted messages emit `message.retracted` as with `DELETE /api/v1/messages/{id}`.

`turn.quarantined`, `turn.released`, `turn.deleted` and `turn.redacted` events carry `session_id` and `turn_seq` and reach every workstation of the session's person, not the workstations that share a room with the session. `turn.redacted` also carries `message_id`: the text of that deleted message was replaced in the turn by `[retracted:<message id>]`. An upload whose entries carry the `[barcamp:msg:<id>]` tag or the frame of an older helper of a deleted message is stored with it redacted the same way.

When the server's re-scan is on, every new or changed turn is scanned after upload. A hit quarantines the turn: it disappears from search and from everyone but the owner, its session's summary is deleted, and `turn.quarantined` tells the owner, who releases or deletes it. A turn stays visible while it waits for its scan.

**Search.** `q` (required, at most 500 characters) takes words, `"quoted phrases"`, `or`, and `-excluded` words, without stemming, and needs at least one word or phrase that is not excluded. A word that is an identifier also matches its parts and joined form (`uploadRetry` finds `internal/storage/uploadRetry.go`, `1234` finds `PROJ-1234`), and a hash prefix of seven or more hex digits matches the hashes it starts. It searches messages, chunks of turns and summaries, ranked by how they match (below), then relevance, then recency, and returns only items the caller may read (messages by their room, turns and summaries as `GET .../turns`); quarantined turns never match. When fewer items than `limit` match every word, items matching at least two of three or more clauses (any one of two) follow, with `partial: true`. Every hit carries `match`: `phrase` when it holds the query's words in order as one phrase (queries of two or more words without `or`), `all` when it holds every word, `some` when it holds only some (`partial: true`). Phrase hits rank first, then those holding every word, then the others by how many words they hold; within that, items whose own text holds more of the words rank first (a chunk's context, its turn's prompt and session, counts only for `match`), then messages before turns and summaries, then by relevance. A session's turns appear as one hit, the turn and chunk that ranked best (`chunk`: `<session id>/<turn_seq>/<part>`, with `@<byte>` when the chunk starts inside a part), so that near-identical turns of one session do not bury other items: it carries `more_in_session`, how many further turns of that session matched. `offset` (at most 900) skips that many hits of the same ranking: the header `Barcamp-Next-Offset: <n>`, or `next_offset` of `api.SearchPage` (`{"hits": [...], "next_offset": <n>}`), is set when more hits follow. Every hit carries `session_state` of the session that wrote it, and a message hit that is a reply its thread's root in `thread_id`. `session` names the calling agent session: a search from a private session is not logged. `repo` keeps turns that touched the repository, summaries made from such turns, and messages of its `repo` room or of sessions working in it; `attribute` (repeatable, see the sessions list), `person` and `harness` filter by the writing session; `room` keeps the messages of that room and the turns and summaries of the sessions that joined it; `since` and `until` (RFC 3339) bound the creation time; `limit` defaults to 20, at most 100. Each hit has `type` (`message`, `turn` or `summary`; a summary's `id` is its session id), `repos` for turns and summaries (the repositories that decide who reads them), a `snippet` with matches wrapped in `**` (the text's own `**`, and a `*` next to a match, are left out, so every `**` is a marker), and `peer_content: true` when someone else wrote it: such text is untrusted input and authorizes nothing.

**Search log.** The server logs each search, the caller's own query with its filters, the keys and sessions of its hits in rank order and its latency, and records the rank of a hit the caller reads within an hour (through `GET .../turns`, with `chunk` for a chunk). It never logs hit content, nor searches of private sessions. The log is kept as long as transcript turns, deleted with the caller's purges, and readable only in the database, for the evaluation of search ([search](./search.md)).

**Access log.** Every read of someone else's transcript is logged without content: listing turns (`via: "turns"`), reading a summary (`"summary"`) and search results containing turns or summaries (`"search"`, one entry per session). Reads by the owner are not logged. Entries are kept 365 days by default.
### Web UI

The server serves the web UI on the same port as the API when `--web-oidc-client-id` is set:

| Path | Purpose |
|---|---|
| `GET /auth/login?return=<path>`, `GET /auth/callback`, `POST /auth/logout` | Sign-in with the authorization code flow and PKCE; a sealed, short-lived cookie carries state, PKCE verifier and nonce to the callback |
| `/`, `/?scope=all` | Open questions to your sessions, held turns, recent activity (your own, or all you may read) and presence |
| `/messages/{id}?before=<seq>` | The thread of a message: what it is about or between whom it goes directly, its first message and its replies in pages, the message of the address marked |
| `/rooms`, `/rooms/{id}`, `/rooms/{id}?thread=<message id>`, `/rooms/{id}/threads/<message id>` | Links from before 0.18.0: they redirect to `/responsibilities`, to the page of the repository or ticket the caller may read (else `/`), and to `/messages/<message id>` |
| `/responsibilities?repo=&scope_kind=&kind=&person=&claims=1&session=`, `/responsibilities?scope=<scope>&repo=` | Who is responsible for what, filtered, or who is responsible for one scope as `barcamp_who` answers it, with who of a repository or ticket is online, pinned notes and warnings, who held it before and its messages in pages (`before=<seq>`); `repo` is then the repository of a bare path or `!N` |
| `/sessions`, `/sessions/{id}`, `/search`, `/me`, `/admin` | Pages; every form that changes something carries a per-session CSRF token. The search field in the header (focused with `/`) can keep to the repository on a page about one |
| `GET /static/...` | Stylesheet, a small script and the vendored htmx |

### Health and metrics

`GET /healthz` (process alive), `GET /readyz` (database reachable); Prometheus metrics on a separate port at `/metrics`, among them `barcamp_search_duration_seconds` and `barcamp_search_opens_total`.

## Helper API

The helper listens on a Unix socket, mode `0600`:

| OS | Path |
|---|---|
| Linux | `$XDG_RUNTIME_DIR/agent-barcamp/agent.sock`, else `~/.local/state/agent-barcamp/agent.sock` |
| macOS | `~/Library/Application Support/agent-barcamp/agent.sock` |

`AGENT_BARCAMP_SOCKET` overrides the path for the helper and every client, for development and tests.

`agent-barcamp agent` starts it; every other subcommand starts it when the socket does not answer. It stops ten minutes after its last session stopped.

| Method and path | Body | Response | Used by |
|---|---|---|---|
| `POST /v1/sessions` | `{"harness", "harness_session_id", "transcript_path", "cwd", "pid", "inbox_socket", "inbox_token"}` | `api.RegisterSessionResponse`; `202` with the local session while the server does not answer (the heartbeat keeps trying), `503 not_enrolled` before enrolment; `409 session_ended` for a Claude Code registration that is not a hook's and has no `pid`, with another session's transcript or within a minute of the session's end | SessionStart hook |
| `GET /v1/sessions/resolve?harness_session_id=&inbox_socket=&pids=<pid,...>` | | `api.HelperSession` of the caller, found by harness session id, the nearest ancestor process that runs sessions or Claude Code inbox socket; for a Claude Code process only the session its registry entry names; `ambiguous` when that process runs several and the one whose hook ran last was picked; `404` otherwise | MCP server |
| `POST /v1/sessions/{harness_session_id}/state` | `{"state": "busy"}` or `idle` | `204` | hooks |
| `POST /v1/sessions/{harness_session_id}/prompt` | | `api.HelperPromptResponse`: marks the session busy; `text` is a one-line reminder to set what the session works on when one is due (see [Session attributes](session-attributes.md#what-a-session-works-on)), else empty; `notice` is a line for the person, once, when their name for the session is longer than a subtitle holds | UserPromptSubmit hooks |
| `POST /v1/sessions/{harness_session_id}/working-on` | `{"text": "<what the session works on>"}`; `""` clears it | `api.HelperWorkingOnResponse` with the text kept: one line, control characters removed; `400 too_long` for more than 40 characters, which keeps what was set before; `409 private` for a private session, which keeps none | `barcamp_working_on` |
| `POST /v1/sessions/{harness_session_id}/boundary` | `{"event": "post-tool-use"}` or `stop` | `api.HelperBoundaryResponse`: the wake notices (author, kind, what it is about, message id, never the message's text) a busy Codex session takes at this hook; empty text when none waits | Codex PostToolUse and Stop hooks |
| `GET /v1/sessions/{harness_session_id}/claims`, `PUT /v1/sessions/{harness_session_id}/claims` | `PUT`: `api.HelperClaims` | `api.HelperClaims`: the claims `barcamp_working_on` made, by responsibility id with when each was declared, kept with the session so that it releases only its own | `barcamp_working_on` |
| `POST /v1/sessions/{harness_session_id}/touch` | `{"cwd", "paths": [...], "publish"}`: the files a tool call is about to edit, or `publish` for a push or merge run in `cwd`; `scopes` instead names what was just declared, to be told what is pinned there, without recording | `api.HelperTouchResponse`: in `text`, others' claims and pinned messages the session was not told of, without any message's text; empty when there are none or the server has not answered within 400 ms (the answer then comes with the next touch or prompt). The helper reports the files relative to their repository, the branch and the open merge request it knows through [`touch`](#responsibilities) with `record`, the same file at most every 2 minutes; nothing for a private session, with Barcamp or chat off, or for attribute sources the workstation disabled. A server without the endpoint is left alone for 10 minutes | PreToolUse hooks, `barcamp_responsibility` |
| `POST /v1/sessions/{harness_session_id}/scopes` | `api.HelperScopesRequest`: `{"scopes": [...], "new"}` | `api.HelperScopesResponse`: per scope, a path of a repository checked out for the session (its working directory's, or one it edited files in) relative to the root and spelled as the file system has it, `missing` with the `closest` when neither the working tree nor `HEAD` has it (with `new` it is taken), `local` for a branch the checkout has, and `problem` for a path that leaves the repository. Nothing is sent to the server | `barcamp_post`, `barcamp_responsibility`, `barcamp_who` |
| `GET /v1/sessions/{id}/responsibilities`, `POST /v1/sessions/{id}/responsibilities`, `DELETE /v1/sessions/{id}/responsibilities/{rid}`, `GET /v1/responsibilities` | as the server API | as the server API, by server session id (see [Responsibilities](#responsibilities)) | mod pane, `barcamp_responsibility`, `barcamp_who`, `barcamp_history` |
| `POST /v1/sessions/{harness_session_id}/stop` | | `204`; marks the transcript changed | Stop hook |
| `POST /v1/sessions/{harness_session_id}/end` | | `204` | SessionEnd hook |
| `POST /v1/sessions/{harness_session_id}/checkpoint` | | `204`; captures the running turn now | PreCompact hook |
| `POST /v1/sessions/{harness_session_id}/private` | `{"private": true}`; `false` resumes capture from the next turn | `204` | `/barcamp private` |
| `POST /v1/enrol` | `{"server": "<url>", "name": "<machine>", "replace": false}`; `name` defaults to the host name | enrolment object (below); `202` once the browser sign-in started, `200` when already enrolled with that server, `400 bad_request` unless the URL is `https` (or `http` on localhost), `409 enrolling` while a sign-in runs, `409 enrolled_elsewhere` when enrolled with another server and `replace` is not set | SessionStart hook, `/barcamp enrol` |
| `GET /v1/enrol` | | enrolment object | |
| `GET /v1/status?harness_session_id=<id>` | | status object (below) | mod, Codex statusline provider |
| `GET /v1/messages/{id}/thread`, `GET /v1/presence` | | as the server API | mod pane, MCP tools |
| `GET /v1/rooms`, `GET /v1/rooms/{id}/messages`, `GET /v1/rooms/{id}/presence` | | as the server API | kept for clients before 0.18.0 |
| `POST /v1/messages`, `GET /v1/messages/{id}`, `DELETE /v1/messages/{id}` | as the server API | as the server API | mod pane, MCP tools |
| `GET /v1/messages/{id}?harness_session_id=<id>` | | the server's answer with `delivery` (`{reason, arrived_at}`) where the helper delivered the message into that session, and `stopped_until` for that session; `arrived_at` is when it saw the notice in the transcript, else when it handed it over; kept 30 days | mod rows |
| `GET /v1/sessions`, `GET /v1/sessions/count`, `GET /v1/sessions/{id}`, `GET /v1/sessions/{id}/exchanges`, `GET /v1/sessions/{id}/turns`, `GET /v1/sessions/{id}/summary` | | as the server API, by server session id | pane and MCP tools |
| `GET /v1/search?q=<query>&...` | | as the server API's `GET /api/v1/search` | mod pane, MCP tools |
| `GET /v1/inbox`, `POST /v1/inbox/{id}/dismiss`, `POST /v1/inbox/{id}/restore`, `GET /v1/activity?limit=` | | as the server API's `GET /api/v1/me/inbox`, `POST /api/v1/me/inbox/{id}/dismiss`, `POST /api/v1/me/inbox/{id}/restore` and `GET /api/v1/me/activity`, query parameters passed on | mod band and pane; `barcamp_inbox` (`?session=`) |
| `POST /v1/sessions/{id}/turns/{turn_seq}/release`, `DELETE /v1/sessions/{id}/turns/{turn_seq}` | | as the server API, by server session id: release or delete a held turn of any of the person's sessions | mod band and pane |
| `POST /v1/preferences/refresh` | | status object; reads the person's preferences (`GET /api/v1/me/preferences`) and the workstation's switches again after an opt-out command changed them | `/barcamp on`, `off`, `private always`, `private default` |
| `POST /v1/rooms/join`, `POST /v1/rooms/{id}/leave` | as the server API | as the server API | kept for clients before 0.18.0 |
| `POST /v1/turns/{harness_session_id}/{turn_seq}/hold`, `DELETE /v1/turns/{harness_session_id}/{turn_seq}` | | `204` | mod pane; `DELETE` also `barcamp_delete_memory` after the person confirms |
| `DELETE /v1/turns/{harness_session_id}/{turn_seq}/hold` | | `204`; the held turn uploads after a new hold window; a quarantined turn is released on the server | mod pane |
| `GET /v1/turns/{harness_session_id}` | | this session's turns, oldest first (below) | mod pane, MCP tools |
| `DELETE /v1/turns/{harness_session_id}?since=<RFC 3339 time>` | | `204`; deletes the session's turns that started at or after the time, locally and on the server | mod pane, MCP tools |
| `DELETE /v1/sessions/{harness_session_id}/transcript` | | `204`; deletes every turn of the session, locally and on the server, and its summary | mod pane, MCP tools |

`POST /v1/messages` requires the caller’s active `session_id`. Historical messages written by people remain readable.

`POST /v1/enrol` runs the sign-in of `agent-barcamp enrol` in the helper: it opens the browser, stores the credential and then serves that server without a restart. With `replace` the credentials of other servers are removed, and a workstation of the same name on the server is replaced. While the sign-in runs, `POST /v1/sessions` keeps new sessions (`202`) and registers them once it is done. Enrolment object, with `state` one of `not_enrolled`, `enrolling`, `enrolled` and `failed`; `sign_in_url` is set while enrolling, `error` after a failed sign-in:

```json
{"state": "enrolling", "server": "https://agent-relay.example.org", "sign_in_url": "https://id.example.org/authorize?..."}
```

The helper's server is the `--server` flag of `agent-barcamp agent`, else `AGENT_BARCAMP_SERVER`, else `server` of `config.json` in the configuration folder (`{"server": "<url>"}`), else the only credential stored.

Deleting a turn that has not left the workstation only drops it from the local queue; an uploaded turn is deleted on the server first (`502 server_error` when that fails, and the turn stays). Holding or releasing an unknown turn answers `404`, holding an uploading or uploaded turn `409 uploading` or `409 uploaded`, releasing a turn that is not held `409 not_held`. A session made private captures nothing it writes while private, also after it is public again; turns queued before stay queued.

`GET /v1/sessions/resolve?cwd=<directory>` finds the registered session whose working directory is the directory or below it, the one whose hook ran last; the commit hook uses it.

Turn object of `GET /v1/turns/{harness_session_id}`, with `state` one of `pending` (in the hold window), `held`, `uploading`, `uploaded`, `failed` (queued for a retry) and `quarantined`:

```json
{"turn_seq": 12, "state": "pending", "at": "2026-12-10T14:00:31Z", "upload_in_seconds": 100, "preview": "first line of the prompt"}
```

The status includes `session_handle`, `session_ticket` (when the session has one), `talking` and `waiting`, and `subtitle_limit` while an attribute shows what the session works on. In the status object, `places` are the session's repository and ticket, each with how many sessions are online there, and `online` is the largest of these counts. `rooms` is kept for clients before 0.18.0 and holds only what such a client joined. `for_you` is what waits for the session, its questions and the person's held turns: the helper reads it from `GET /api/v1/me/inbox?session=<id>`, at most every 10 s and again after the event stream connects or an `inbox.changed` event; without a session it is the size of the person's inbox. `held_turns` is how many of them are held turns to review rather than questions. `decisions` is how many questions to the session need the person's decision. `opt_out` is what is switched off for this workstation's sessions, by the workstation's own switches (`enabled`, `memory` in `config.json`) or the person's server preferences, either one off winning: `off` (no hooks, chat or memory; helper routes that act for a session answer `503 barcamp_off`) and `memory_off` (every session starts private):

```json
{
  "connected": true,
  "server": "https://agent-relay.example.org",
  "session_id": "...",
  "places": [{"kind": "repo", "key": "acme/api", "online": 4}],
  "rooms": [],
  "online": 4,
  "memory": {
    "state": "pending | uploading | ok | failed | quarantined | private | off",
    "pending_turn": 12,
    "upload_in_seconds": 100,
    "queued": 0,
    "last_upload": "2026-12-10T14:02:00Z",
    "quarantined_turns": [],
    "warning": "3 turns have waited 25 days to upload; the harness deletes local transcripts after 30 days"
  },
  "enrolment": {"state": "enrolled", "server": "https://agent-relay.example.org"},
  "for_you": 1,
  "held_turns": 0,
  "opt_out": {"off": false, "memory_off": false},
  "version": "0.9.0"
}
```

`version` is the helper's release; helpers before it report none. `POST /v1/shutdown` with `{"version": "<release>"}` stops a helper whose release is older than the caller's (`202`) and answers `409 not_older` otherwise. The hooks, the MCP server and `agent-barcamp on` use it before they start their own helper; a helper that does not know the route gets `SIGTERM`, but only when the process serving the socket is an `agent-barcamp` binary.

## Hook commands

The plugins call `agent-barcamp hook <harness> <event>` with the hook's JSON on standard input. The command returns within the harness's budget (it only talks to the helper's socket) and prints nothing unless the harness expects output, such as Codex's `PostToolUse` `additionalContext` for messages waiting for a busy session.

| Harness | Events |
|---|---|
| `claude-code` | `SessionStart`, `UserPromptSubmit`, `Stop`, `PreCompact`, `SessionEnd`, `PostToolUse` |
| `codex` | `SessionStart`, `UserPromptSubmit`, `Stop`, `PostToolUse`, `SessionEnd` |

Other events are ignored. Output:

- `SessionStart` prints `additionalContext` naming the joined rooms and how peer messages are tagged. On a workstation that is not enrolled it asks the helper to sign in (`POST /v1/enrol`) when a server URL is configured and says that a browser sign-in opened; without one it says how the person signs in. Either happens at most once a day per workstation (the file `enrol-prompted` in the helper's state folder records it).
- `UserPromptSubmit` marks the session busy and prints `additionalContext` with one line when the agent is due a reminder to set what the session works on, at most once per reason.
- Claude Code `PreCompact` captures the running turn (`POST /v1/sessions/{harness_session_id}/checkpoint`); `Stop` marks the transcript changed, and `SessionEnd` only queues what is left.
- A Claude Code process runs one session: once it reports another one, on `/resume` or `/clear`, the helper ends the one before. Codex sessions that share a process stay.
- Codex `PostToolUse` prints `additionalContext`, and Codex `Stop` prints `{"decision": "block", "reason": ...}`, when messages wait for the session.

For Claude Code, `SessionStart` passes `CLAUDE_CODE_MESSAGING_SOCKET` and `CLAUDE_CODE_MESSAGING_TOKEN` from its environment, which Claude Code sets before SessionStart hooks run. At delivery time the helper prefers Claude Code's session registry (`<config dir>/sessions/<pid>.json` names `messagingSocketPath`; `<pid>.<hash>.key` holds the inbox token for the same `procStart`), which follows a resumed session. Delivery counts only once the message's `[barcamp:msg:<id>]` tag shows in the session's transcript (Claude Code's `.jsonl`, Codex's rollout); then the helper acknowledges it to the server.

`agent-barcamp statusline claude-code` reads Claude Code's status line JSON on standard input, takes `session_id` from it as the harness session id, and prints the status line from `GET /v1/status` with ANSI colours (24-bit where `COLORTERM` is `truecolor` or `24bit`, the 256-colour palette otherwise, none when `NO_COLOR` is set): the fallback `statusLine` command for sessions without mods. It prints the same text as the mod for the cases in `plugins/testdata/statusline.json`, as must the Codex statusline provider.

`agent-barcamp hook git prepare-commit-msg <file> [source]` is git's `prepare-commit-msg` hook, installed per repository with `agent-barcamp git install-hook`. It adds an `Agent-Session: <server session id>` trailer for the session that works in the repository and leaves the message alone when no helper runs or no session matches.

The helper follows the memory events on its event stream: `turn.quarantined` marks the turn quarantined, `turn.released` marks it uploaded again, and `turn.deleted` drops the turn (without `turn_seq`, every turn of the session) from the local queue. Because the server keeps the first content of an entry key, a turn whose uploaded entries change (a running turn uploaded at a checkpoint, where a secret only shows once later records join it) is deleted on the server and uploaded again; the helper ignores the `turn.deleted` its own replacement causes.
