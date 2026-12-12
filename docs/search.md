# Search

## Overview

Search finds chat messages, transcript turns and session summaries across everything you may read. It runs on PostgreSQL's built-in full-text search with the `simple` configuration (no stemming, so identifiers stay intact), plus optional use of the `pg_trgm` contrib extension. No other extension and no external search engine is needed, so search works on stock PostgreSQL, managed offerings included.

This document describes how search indexes and ranks items, how the index is kept in step with deletions, how search is measured, and the evaluation and load-test results that the current design is based on.

## How items are indexed

### Turns as chunks

A turn can hold hundreds of kilobytes of tool output. Indexing it as one document has three problems: the tsvector approaches PostgreSQL's limits (1 MB, positions capped at 16,383), a long tool output outranks the short prompt that answers a query, and ranking reads the whole tsvector of every match. So each turn is split into chunks (`internal/textsearch`, `Chunks`):

- Consecutive parts of the turn (prompts, assistant text, thinking, tool calls, tool outputs, as `transcript.Parts` splits them) are grouped until a chunk reaches 4 KiB; no chunk exceeds 8 KiB, and larger parts are split into windows at line ends.
- Of a tool output only the first 16 KiB and the last 8 KiB are indexed (errors and summaries tend to sit at the end), of a tool call the first 8 KiB, and of a turn at most 512 KiB.
- A line that repeats within a chunk's tool output is indexed once, so that log spam cannot outweigh prose.

Each chunk has a readable, stable id, `<session id>/<turn_seq>/<part>`, with `@<byte>` when it starts inside a part (`9b2e…/12/7@8192`). The id is an anchor into the turn, so `barcamp_session` can open the turn there without a server-side lookup.

Each chunk's tsvector weighs its fields with `setweight`:

| Weight | Field | Rank weight |
|---|---|---|
| A | Context: the repositories the turn touched and the attribute values every reader sees, the first line of the turn's prompt, the tools the chunk calls | 1.0 |
| B | Prompts, assistant text, thinking | 0.4 |
| C | Tool calls with their tool's name | 0.2 |
| D | Tool output | 0.1 |

The context makes a chunk deep inside a turn findable by what the turn was about. Attribute values that only the session's owner sees are never indexed, because hits are shown to every reader.

!!! note
    The session summary is not part of the chunk context: it is written after the session ends, and every deletion or redaction of a turn deletes it again. The summary is indexed as its own document instead, with the repositories of the turns it was made from and the session's attributes.

### Identifier expansion

PostgreSQL's parser keeps `internal/store/searchIndex.go` as one token and reads `PROJ-1234` as `proj` followed by the number `-1234`, so neither `searchIndex` nor `1234` finds them. `textsearch.Terms` therefore appends to each field the parts of every identifier it contains: path segments, dotted parts, and for camelCase, snake_case, kebab-case and letter-digit words their joined form and parts. `internal/store/searchIndex.go` adds `internal store searchindex.go searchindex search index go`; `PROJ-1234` adds `proj1234 proj 1234`. Hashes, UUIDs and timestamps add nothing: the parser indexes hashes whole, and query-side prefix matching covers hash prefixes.

Messages and summaries get the same expansion in a separate tsvector column that search matches together with the text.

## How queries run

### Query syntax and expansion

Queries use websearch syntax: words, `"quoted phrases"`, `or` between items, and `-excluded` words or phrases. `textsearch.Parse` turns them into `to_tsquery` text and expands each word the same way as indexed text: `uploadRetry` becomes `('uploadRetry' | 'uploadretry' | 'upload' <-> 'retry')`, a path becomes its segments, and a hex word of seven or more characters becomes a prefix match (`'9f3c2a7':*`). The original form is always kept. A query needs at least one word or phrase that is not excluded.

### Relaxation

All clauses must match first. When fewer items than the requested limit match, search adds items that match at least two clauses of a query with three or more (any one clause of a query with two), marked `partial: true`, after the full matches. Among partial matches, items matching more clauses rank first. Exclusions apply either way.

Requiring two clauses keeps a relaxed query from matching everything that contains one common word, which would push older relevant items out of the ranked set (see the next section).

### Match bands

`ts_rank_cd` rewards volume: a long turn that repeats one query word, or whose every chunk carries the query's words in its context, outscores a short message that holds every word once. Search therefore orders candidates in bands before relevance, and reports the first band as each hit's `match`:

1. Items holding the whole query as a phrase, in order (`phrase`, only for queries of two or more words without `or`), then items holding every clause (`all`), then the others (`some`) by how many clauses they hold.
2. Within that, items whose own text holds more clauses. A chunk's context (weight A: the session's attributes and the turn's prompt) is shared by every chunk of the turn and is left out here, so the chunk where the words occur together wins over a chunk of test output that repeats one of them.
3. Then messages before turns and summaries: they are written for others to read.
4. Then the fused relevance score.

A session's turns then show as one hit, the turn and chunk that ranked best, with `more_in_session` counting the session's other matching turns.

### Ranking and its cost

`ts_rank_cd` has no corpus statistics and its cost grows with the number of matches, because it reads every matching tsvector. Search therefore:

1. Applies the filters (repository, attributes, person, harness, time window) and the repositories to skip before ranking. Chunks carry their turn's repositories, so a repository filter matches a turn that touched it, and a turn that touched any repository found unreadable is skipped. Only the filters that are set appear in the statement, and each search is planned with its parameters, so that PostgreSQL estimates the matches of this query rather than a generic one.
2. Takes the 1,000 newest matches of each kind (messages, chunks, turns not chunked yet, summaries) and ranks only those, with normalization flag 1 (divide by 1 + log of the document length). Chunks are joined to their turns only after this cap, because the planner misjudges that join.
3. Pages through the ranked candidates with a keyset cursor; the server checks permissions per page and drops a session's further turns and chunks, so a session's turns appear once, with the best chunk. `offset` reruns this and skips the hits before it.
4. Builds snippets only for the returned page, by highlighting the query's words and identifier parts in Go.

A query bounded in time (`since`, `until`) is planned with the bounds in the statement itself, so PostgreSQL skips monthly partitions outside the window. `barcamp_search` searches the last 90 days unless the agent passes `since` or `until`, and says so in its answer; the HTTP API and the web UI apply no default.

### Trigram fusion

With `pg_trgm` available (`--search-trigram`, default on), a second ranking finds the newest chunks whose identifiers contain the query's identifier fragments (words with digits, joining characters or inner capitals, such as `searchInd` or `PROJ-12`), one indexed `LIKE` per fragment, ordered by how many fragments are whole parts of an identifier, then recency. Trigram similarity functions are not used for ordering: over a chunk's identifiers they cost about a millisecond per row. It is fused with the full-text ranking by reciprocal rank fusion (k = 60), which needs no score calibration. Without the extension, search runs without this leg.

## Keeping the index consistent

- An upload, a retraction redaction (see [design, deletion](./design.md#deletion)) and the background indexer rewrite a turn's chunks in the same transaction as the turn.
- Deleting turns (by the owner, an administrator, a purge or retention) deletes their chunks in the same statement or transaction. There is no foreign key: one would keep empty turn partitions from being dropped.
- Chunks of quarantined turns never match, and private sessions upload nothing, so nothing of them is indexed.
- Chunks are partitioned by month like turns and dropped with them.

### Migration from whole-turn search

Migration `0006_search` only adds tables, columns and indexes, so it does not block startup. A background job on every replica (`IndexBacklog`) then chunks older turns newest first and fills the expansion of older messages and summaries, a hundred items at a time, skipping rows another replica holds. It is idempotent and resumes after a restart. Until a turn is chunked, search finds it through its old `index_text`; chunked turns keep an empty `index_text`, which a later release drops together with its index.

## Measuring search

### Search log

The server logs every search: the caller's own query and filters, the keys and sessions of the hits in rank order, whether hits were relaxed, and the latency. Reading a hit within an hour afterwards (opening a chunk, or listing the turns of a hit's session) records its rank in `search_opens`, an implicit relevance label. Searches from private sessions (named by the `session` parameter) are not logged, hit content never is, the log is kept as long as transcript turns and purges delete it. It is readable only in the database. Useful queries:

```sql
-- searches per opened hit, and the mean rank of opened hits, per week
SELECT date_trunc('week', l.at) AS week, count(DISTINCT l.id) AS searches,
       count(o.*) AS opens, avg(o.rank) AS mean_rank
FROM search_log l LEFT JOIN search_opens o ON o.search_id = l.id
GROUP BY 1 ORDER BY 1;

-- queries that found nothing, or nothing anyone opened
SELECT query, count(*) FROM search_log l
WHERE NOT EXISTS (SELECT 1 FROM search_opens o WHERE o.search_id = l.id)
GROUP BY query ORDER BY count(*) DESC LIMIT 50;
```

`barcamp_search_duration_seconds` and `barcamp_search_opens_total` expose latency and opens as Prometheus metrics.

### Evaluation set

`internal/searcheval` holds a synthetic corpus and a labelled query set: 30 hand-written sessions with code paths, ticket keys, SHAs, logs, diffs and chat messages among 160 generated sessions of long test logs, service logs, diffs and pod listings that share their common words, and 46 queries with their relevant turns, summaries and messages in five categories: identifier fragments (17), natural-language questions (12), multi-word queries with a word the relevant item lacks (8), phrase, exclusion and `or` syntax (6), and crowded queries (3), where one short message holds every word among a 40-turn session and chat that repeat some of them. Run it against a test database:

```sh
# BARCAMP_SEARCH_EVAL=fts leaves the trigram leg out
BARCAMP_TEST_DATABASE_URL=postgres://<user>@<host>:<port>/<db>?sslmode=disable \
BARCAMP_SEARCH_EVAL=1 go test -run TestSearchEvaluation -v ./internal/server/
```

It searches through the HTTP API as an agent would and reports recall@10, nDCG@10 (binary relevance) and MRR per category. It takes about 10 seconds and does not run in CI.

!!! warning
    The corpus is synthetic and small. It shows which failure modes a change fixes, not how good search is on real transcripts; use the search log for that.

### Results

Before (whole turns, `websearch_to_tsquery`, `ts_rank_cd` without normalization):

| Category | Queries | Recall@10 | nDCG@10 | MRR |
|---|---|---|---|---|
| identifier | 17 | 0.353 | 0.353 | 0.353 |
| multi-word | 8 | 0.125 | 0.125 | 0.125 |
| natural | 12 | 0.333 | 0.352 | 0.417 |
| syntax | 6 | 1.000 | 1.000 | 1.000 |
| all | 43 | 0.395 | 0.401 | 0.419 |

After (this design, with and without the trigram leg alike):

| Category | Queries | Recall@10 | nDCG@10 | MRR |
|---|---|---|---|---|
| identifier | 17 | 1.000 | 0.998 | 1.000 |
| multi-word | 8 | 1.000 | 0.990 | 1.000 |
| natural | 12 | 0.917 | 0.936 | 1.000 |
| syntax | 6 | 1.000 | 1.000 | 1.000 |
| all | 43 | 0.977 | 0.979 | 1.000 |

Steps on the way, all queries:

| Variant | Recall@10 | nDCG@10 | MRR |
|---|---|---|---|
| Chunks, expansion, weights, OR fallback over any clause | 0.884 | 0.892 | 0.930 |
| Same, trigram leg ordered by recency | 0.884 | 0.884 | 0.919 |
| + partial matches ranked by matched clauses, summaries with session context, trigram leg by similarity or whole-part matches | 0.919 | 0.931 | 0.977 |
| + relaxation requires two of three or more clauses | 0.977 | 0.979 | 1.000 |
| Normalization 2 (divide by length) instead of 1 | 0.977 | 0.956 | 0.965 |
| Normalization 1\|4 instead of 1 | 0.977 | 0.975 | 0.988 |

The two remaining misses are natural-language queries whose words differ in form from the text (`tokens`/`token`, `rotating`/`rotation`, `migrated`/`Replace webpack with vite`): without stemming they need a semantic leg, which this design leaves for later.

Match bands and one hit per session, measured with the crowded queries added (46 queries; before: relevance only, two turns per session):

| Category | Queries | nDCG@10 before | MRR before | nDCG@10 after | MRR after |
|---|---|---|---|---|---|
| crowded | 3 | 0.667 | 0.556 | 1.000 | 1.000 |
| identifier | 17 | 0.998 | 1.000 | 0.961 | 0.971 |
| multi-word | 8 | 0.990 | 1.000 | 1.000 | 1.000 |
| natural | 12 | 0.936 | 1.000 | 0.936 | 1.000 |
| syntax | 6 | 1.000 | 1.000 | 1.000 | 1.000 |
| all | 46 | 0.959 | 0.971 | 0.969 | 0.989 |

Without the trigram leg, all queries go from 0.959 to 0.961 nDCG@10 and from 0.971 to 0.978 MRR, the crowded ones from 0.833 to 1.000 and 0.778 to 1.000. Before, the warning that answers `FetchUserProfile deprecated alias` ranked third, below two turns of the session that kept repeating the words. The identifier category loses where its labels count two turns of one session (`1234`: the second turn is now behind `more_in_session`) and where the summary, which holds the ticket number in its text, now ranks above the turn that holds it only in its context (`1777`).

### Load test

`TestSearchLoad` uploads generated turns (long test logs, service logs, diffs and pod listings, 40 turns per session) through the store and times ten queries ten times each through the HTTP API, from broad (`error`) to selective (`TestUploadInvoice`):

```sh
BARCAMP_TEST_DATABASE_URL=... BARCAMP_SEARCH_LOAD=100000 go test -run TestSearchLoad -timeout 60m -v ./internal/server/
```

Results on one workstation (16 cores, PostgreSQL 17.12 with `shared_buffers` of 512 MB and `work_mem` of 32 MB, server and database on the same host), with 100,000 turns (2,500 sessions) loaded:

| | Before | After |
|---|---|---|
| Indexed units | 100,000 turns | 304,302 chunks |
| Size on disk (turns, chunks, their indexes) | 1,782 MB | 432 MB turns + 2,379 MB chunks, trigram index included |
| Upload of all turns | 1 min 51 s | 3 min 22 s |
| Search p50 | 1,683 ms | 73 ms |
| Search p95 | 4,543 ms | 770 ms |
| Search max | 5,236 ms | 1,019 ms |

Latency per query, first round:

| Query | Before | After |
|---|---|---|
| `error` | 1,819 ms | 38 ms |
| `upload times out` | 1,887 ms | 43 ms |
| `context deadline exceeded` | 1,113 ms | 470 ms |
| `CrashLoopBackOff` | 532 ms | 277 ms |
| `invoice payment` | 2,467 ms | 63 ms |
| `TestUploadInvoice` | 186 ms | 796 ms |
| `request_id` | 4,715 ms | 236 ms |
| `"leaks memory"` | 5,236 ms | 41 ms |
| `cluster pod restarts` | 1,159 ms | 129 ms |
| `schema migration fails` | 3,575 ms | 70 ms |

Before, every search ranked all matching turns: `invoice payment` matched 70,038 turns, and `ts_rank_cd` read each of their TOASTed tsvectors (2.85 s of the statement). After, the main statement for `context deadline exceeded` (52,221 matching chunks) spends its time like this (`EXPLAIN ANALYZE`, abridged):

```text
Limit (actual time=185.4 rows=100)
  Sort  (top-N by score)
    Append                                                    -- one leg per kind of item
      Nested Loop (actual time=141.9..149.8 rows=1000)        -- chunks, then their turns
        Limit (rows=1000)                                     -- the cap: 1,000 newest matches
          Sort (actual time=141.8 rows=1000)  Sort Key: c.created_at DESC
            Hash Join (actual time=24.7..101.8 rows=52221)    -- with sessions, filters applied
              Bitmap Heap Scan on turn_chunks_y2026m12 (actual time=23.2..75.9 rows=52221)
                Bitmap Index Scan on turn_chunks_y2026m12_tsv_idx  Index Cond: (tsv @@ '...')
              Hash  Seq Scan on sessions (rows=2500)
        Index Scan on turns_y2026m12 (loops=1000)             -- quarantine check per capped chunk
  ts_rank_cd over the 1,000 capped chunks: about 35 ms
```

Statements for queries with identifier fragments (`TestUploadInvoice`, `request_id`, `CrashLoopBackOff`) also run the trigram leg, which costs a few hundred milliseconds when a fragment occurs in many chunks; `TestUploadInvoice` is the one query that got slower, because the old search found it as one rare token. Time-bounded searches, as `barcamp_search` makes by default, prune the monthly partitions outside the window; this load test puts all turns in one month and so shows the unbounded cost.

!!! note
    Chunks take more space than whole turns did. Each chunk stores its text, a weighted tsvector with identifier expansions and its identifiers, and with `pg_trgm` a trigram index covers those identifiers: in this test 2.4 GB of chunks for 432 MB of turns, against 1.8 GB for turns with their old index before. Plan disk space for the upgrade accordingly.

## Further reading

- [Design](./design.md): permissions, deletion and retention, which search follows
- [API](./api.md): the search endpoint and the search log
- [Deployment](./deployment.md): the `--search-trigram` flag and the upgrade
