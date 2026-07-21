# reddit-agent

A read-only, agent-first CLI for fetching Reddit posts, reconstructing comment corpora, storing them locally, and supporting efficient follow-up analysis.

`reddit-agent` is designed for AI agents first: JSON-only stdout, stable Reddit IDs, bounded output, explicit completeness metadata, local persistence, progressive retrieval, and machine-readable command discovery.

The primary use case is simple:

> Give an agent a Reddit URL, let the CLI do the ugly retrieval and deduplication work, then let the agent explain the thread and the opinions in the comments.

## Why this exists

A Reddit page is not a complete comment corpus. Different Reddit sort modes can expose different comment objects, continuation nodes require recursive expansion, and the visible comment count does not prove that every object was retrieved.

A naive scraper hands all of that uncertainty to the model and hopes for the best. That is how you get confident summaries of incomplete data—a small bullshit factory with a progress bar.

`reddit-agent` instead:

- accepts ordinary Reddit post and comment URLs;
- reads Reddit's browser-facing Shreddit HTML endpoints;
- recursively expands `more comments` continuations;
- fetches across ranking modes when `--sort all` is requested;
- deduplicates comments by stable `t1_` fullname;
- preserves parent links, depth, order, score, author, timestamp, and permalink;
- stores the latest corpus in SQLite;
- reports exactly why a corpus is complete or incomplete;
- pages stored comments without another network request;
- supports FTS5 search and comment-context follow-ups;
- never votes, posts, edits, deletes, or performs another Reddit write.

## Status

This is an early public-ready implementation built around Reddit's current, undocumented Shreddit web surface. The parser and recursive expansion logic have fixture-backed tests, and the complete workflow has been exercised against live Reddit threads.

Undocumented endpoints can drift. Treat schema failures as a signal to update the parser, not as permission to silently return partial garbage.

### Live acceptance snapshot

The complete workflow was exercised against the example OpenAI thread in this README. At `2026-07-20T18:52:32Z`, a cross-sort fetch reported:

```text
declared_total: 47
fetched_unique: 47
unresolved_more: 0
failed_more: 0
orphaned_comments: 0
complete: true
stop_reason: exhausted_across_sorts
```

That is evidence for one timestamped snapshot, not a permanent promise about an active thread. The same discussion had exposed only 42 comments on an earlier run.

## Install

Requires Go 1.26 or newer.

### From source

```bash
git clone https://github.com/prrcarvalho/reddit-agent.git
cd reddit-agent
go build -trimpath -o bin/reddit-agent ./cmd/reddit-agent
```

Optionally install it on your user PATH:

```bash
mkdir -p ~/.local/bin
go build -trimpath -o ~/.local/bin/reddit-agent ./cmd/reddit-agent
```

Once the repository is published, Go installation will also be available as:

```bash
go install github.com/prrcarvalho/reddit-agent/cmd/reddit-agent@latest
```

## Quick start

Inspect the machine-readable command surface:

```bash
reddit-agent schema --pretty
reddit-agent schema thread.fetch --pretty
```

Check the runtime and local store:

```bash
reddit-agent doctor --pretty
```

Fetch a Reddit thread as a complete cross-sort corpus while keeping immediate output small:

```bash
reddit-agent thread fetch \
  'https://www.reddit.com/r/OpenAI/comments/1v1objy/we_are_completely_underestimating_the_absolute/' \
  --sort all \
  --max-comments 5000 \
  --max-requests 200 \
  --timeout 2m \
  --limit 1
```

The complete corpus is persisted even when `--limit 1` bounds stdout.

Inspect its status without refetching:

```bash
reddit-agent status t3_1v1objy --pretty
```

Page through every stored comment:

```bash
reddit-agent comments list t3_1v1objy --offset 0 --limit 200
reddit-agent comments list t3_1v1objy --offset 200 --limit 200
```

Follow `data.output.next_offset` until it is absent.

Search the local corpus:

```bash
reddit-agent comments search t3_1v1objy 'open source' --limit 20
```

Retrieve one comment with its ancestors and direct replies:

```bash
reddit-agent comment show t1_oyp0op2 --replies 50
```

## Commands

| Command | Network | Purpose |
|---|---:|---|
| `thread fetch URL` | yes | Fetch, expand, normalize, deduplicate, and persist a thread |
| `thread show ID_OR_URL` | no | Return the latest stored post and a bounded comment prefix |
| `comments list ID_OR_URL` | no | Page through stored comments deterministically |
| `comments search ID_OR_URL QUERY` | no | Search stored comment bodies and authors |
| `comment show t1_ID` | no | Return one comment with ancestors and direct replies |
| `status [ID_OR_URL]` | no | Inspect store and corpus completeness |
| `doctor` | no | Check runtime, SQLite, and FTS5 support |
| `schema [COMMAND]` | no | Discover commands and contracts as JSON |
| `version` | no | Return the CLI version |

Run `reddit-agent schema` for the authoritative surface.

## Complete-corpus workflow

Use `--sort all` when the user asks about the whole discussion.

```bash
reddit-agent thread fetch URL --sort all --max-comments 5000 --max-requests 200 --timeout 2m --limit 1
```

This queries:

- `confidence`
- `new`
- `top`
- `controversial`
- `old`
- `qa`

The results are unioned by stable comment fullname. This matters because Reddit can expose an object in one ranking view while omitting it from another.

Use a single sort only when the ranking itself is part of the question—for example, "What are the top-ranked reactions?"

## Output contract

Every invocation writes exactly one JSON object to stdout while stdout remains writable. If the output sink itself fails, the process exits `70`; it cannot safely append a second error object to a partial write.

Success:

```json
{
  "schema": "reddit-agent/thread.v1",
  "ok": true,
  "data": {}
}
```

Failure:

```json
{
  "schema": "reddit-agent/error.v1",
  "ok": false,
  "error": {
    "code": "invalid_url",
    "message": "...",
    "retryable": false,
    "details": {}
  }
}
```

Operational warnings and diagnostics go to stderr, so redirecting stdout always produces valid JSON:

```bash
reddit-agent thread fetch URL --sort all >thread.json 2>thread.stderr
```

`--json` is accepted as a harmless explicit flag, but JSON is already the default. Add `--pretty` only for human inspection.

Public error envelopes use stable, redacted messages. They do not echo input URLs, URL queries, local paths, verification tokens, or transport internals.

## Completeness contract

Never infer completeness from the number of returned comments. Inspect `data.completeness`.

Important fields:

| Field | Meaning |
|---|---|
| `complete` | Whether the CLI can account for the declared corpus |
| `stop_reason` | Why retrieval stopped |
| `declared_total` | Largest upstream comment total observed |
| `fetched_unique` | Unique `t1_` comments in the durable corpus |
| `unresolved_more` | Remaining continuation nodes |
| `failed_more` | Failed continuation requests |
| `orphaned_comments` | Comments whose parent was not recovered |
| `more_attempted` | Continuation requests attempted |
| `more_succeeded` | Continuation requests successfully parsed |

Common stop reasons:

- `exhausted` — one sort was fully traversed;
- `exhausted_across_sorts` — the cross-sort union accounts for the declared corpus;
- `declared_count_mismatch` — traversal ended but Reddit declared more comments than were exposed;
- `max_comments` / `max_comments_across_sorts` — the configured object budget was reached;
- `max_requests` / `max_requests_across_sorts` — the shared expansion-request budget was reached;
- `deadline` / `deadline_across_sorts` — the network-retrieval deadline was reached;
- `expansion_transient` / `expansion_transient_across_sorts` — a continuation failed transiently and may be retried;
- `expansion_schema` / `expansion_schema_across_sorts` — continuation markup failed strict validation or parsing;
- `expansion_permanent` / `expansion_permanent_across_sorts` — a non-retryable continuation request failed;
- `unsafe_continuation` / `unsafe_continuation_across_sorts` — Reddit exposed or redirected a continuation outside the strict read-only route contract;
- `orphaned_comments` / `orphaned_comments_across_sorts` — retrieved comments still lack recovered parents;
- `transient_failure_across_sorts`, `schema_failure_across_sorts`, or `permanent_failure_across_sorts` — a later ranking view failed after earlier views had already produced usable data;
- `partial_across_sorts` — at least one ranking traversal ended operationally incomplete.

Operational partial results—including orphaned hierarchies—exit `5` and include both usable `data` and a structured `error`. Deadlines, transient access interruptions, transient expansion failures, and generic cross-sort interruptions are retryable. Schema, permanent, unsafe-continuation, and orphan failures are not. User-selected object/request bounds and an exhausted declared-count mismatch return `0` with `complete: false`; the requested bounded operation still succeeded.

The client requires a valid nonnegative declared total from the post page or initial comment response. Missing or malformed totals are schema failures, never implicit zeroes.

A deleted comment may still exist as a stable object with an empty body. Preserve it for tree integrity; do not invent its text or stance.

## Progressive retrieval

Fetching and prompting are separate concerns.

- `--max-comments` is 1–5000 (default 500) and bounds the durable unique-comment union across all requested sorts. Within each ranking view, comments are consumed as a depth-first tree prefix: each comment is followed by its visible or expanded replies before the next sibling, and every nested reply counts toward the same bound.
- `--max-requests` is 0–200 (default 20) and bounds expansion requests shared across every ranking view: continuation POSTs first, then focused-comment GETs used to recover replies omitted from ranking feeds. Each requested sort can additionally use one baseline post-page GET, one comment-tree GET, and at most one verification-challenge GET; same-origin GET redirects are capped at 10 per GET. Baseline GETs are outside the expansion budget but inside the single retrieval deadline and per-response byte bound.
- `--max-bytes` is 65,536–67,108,864 (default 8,388,608) and bounds decoded bytes separately for each upstream response.
- `--timeout` is 1s–5m (default 45s) and is one deadline for all network retrieval across requested sorts. Local SQLite persistence follows under a separate 5s busy timeout.
- `--limit` is 1–2000 (default 100) and bounds immediate comment objects; post and completeness metadata are always returned.
- `comments list --offset N --limit N` accepts offsets through 10,000,000 and returns at most 2000 comments per page.
- `comments search` accepts a non-empty query of at most 4096 UTF-8 bytes and returns at most 200 results.
- `comment show` returns at most 200 direct replies; ancestors are bounded by the stored corpus.

For large threads, fetch once, inspect completeness, then analyze pages. Do not repeatedly hit Reddit or inject thousands of comments into one model call.

## Local storage

Default database path:

```text
~/.local/share/reddit-agent/state.db
```

Override it with either:

```bash
reddit-agent --store /path/to/state.db status
```

or:

```bash
export REDDIT_AGENT_STORE=/path/to/state.db
```

The store uses SQLite with strict tables, foreign keys, verified WAL journaling, full synchronous durability, a 5-second busy timeout, transactional snapshot replacement, and FTS5 when available. Each open reinstalls the expected FTS triggers and rebuilds the external-content index so stale triggers or comments written before FTS availability cannot silently disappear from search. If FTS setup is incompatible, its triggers are disabled and bounded substring search remains available.

Database, WAL, shared-memory, and rollback-journal files are restricted to owner-only permissions on POSIX systems. The store rejects database and sidecar symlinks, final-parent symlinks, insecure mutable directory chains, database-path replacement during SQLite's initial open, and unknown newer schema versions. Before committing, it also checks canonical IDs and URLs, parent/depth/order consistency, counters, declared totals, continuation outcomes, and complete-state invariants. The client rejects cross-origin continuations and redirects, every continuation redirect, unsafe Reddit URL path segments, unexpected response media types, missing or conflicting identities, malformed totals, off-origin or noncanonical permalinks, malformed/multiple continuation trees, and unrecognized Shreddit responses. Valid totals can vary while a thread changes; the manifest records the largest valid total observed. The fetch fails schema validation if its unique-comment union exceeds that maximum.

Remote fetches replace the latest stored snapshot for a thread. Local reads do not contact Reddit.

## Exit codes

| Code | Meaning |
|---:|---|
| `0` | Requested bounded operation fulfilled |
| `2` | Invalid arguments or command |
| `3` | Thread, comment, or schema entry not found |
| `4` | Network fetch failed |
| `5` | Partial operational retrieval failure |
| `6` | Local store failure |
| `7` | Upstream schema drift |
| `70` | Internal/output failure |

Always parse the JSON error body as well as the exit code.

## Agent usage

This repository includes [`SKILL.md`](./SKILL.md), a concise Hermes workflow that teaches an agent when to fetch, when to reuse the store, how to prove corpus coverage, how to page large threads, and how to cite stable comment IDs. It stays under 200 lines so loading the skill does not bury the task under its own manual.

Install the skill in Hermes using the raw public URL once the repository is published:

```bash
hermes skills install \
  https://raw.githubusercontent.com/prrcarvalho/reddit-agent/main/SKILL.md \
  --name reddit-agent
```

For local development, copy or symlink `SKILL.md` into a Hermes skill directory and run `/reload-skills` or begin a fresh session.

## Development

Run all tests:

```bash
go vet ./...
go test -race ./...
```

Build the binary:

```bash
go build -trimpath -o bin/reddit-agent ./cmd/reddit-agent
```

Exercise the non-network command contract:

```bash
./bin/reddit-agent schema --pretty
./bin/reddit-agent --store "$(mktemp -d)/state.db" doctor --pretty
```

Repository structure:

```text
cmd/reddit-agent/       executable entry point
internal/cli/           command parsing and JSON contracts
internal/client/        bounded Reddit/Shreddit HTTP client
internal/shreddit/      HTML page and fragment parser
internal/redditurl/     Reddit URL normalization
internal/store/         SQLite persistence and local queries
internal/model/         stable domain types
docs/discovery.md       sanitized notes for the implemented read endpoints
SKILL.md                 Hermes operating workflow
```

## Safety, privacy, and Reddit terms

- As reviewed on 2026-07-21, Reddit's [User Agreement](https://redditinc.com/policies/user-agreement) prohibits scraping without prior written consent unless another term or agreement permits it, and the [Developer Terms](https://redditinc.com/policies/developer-terms) impose additional access, retention, attribution, and use restrictions. Personal or research intent alone is not blanket permission. Run this CLI only when your access and use are expressly authorized, and re-check the current terms before every deployment.
- The CLI is remotely read-only.
- It does not accept Reddit credentials.
- It does not log cookies or bearer tokens.
- Local databases may contain public post and comment text; protect or delete them according to your own privacy requirements.
- Reddit's internal endpoints, robots policy, and terms can change. Never use this project for commercial, high-volume, model-training, surveillance, or other restricted access without the agreements and permissions Reddit and applicable rightsholders require.
- Do not use it to evade access controls, harass users, or build surveillance datasets.

## Design principles

The implementation follows an agent-first contract inspired by Peter Steinberger's CLI practices:

1. expose user tasks rather than raw endpoint trivia;
2. keep stdout structured and stderr operational;
3. bound network work and prompt output separately;
4. persist expensive retrieval for cheap follow-ups;
5. expose stable IDs and explicit completeness;
6. provide progressive machine-readable discovery;
7. make remote writes impossible, not merely discouraged;
8. move pagination, deduplication, and hierarchy reconstruction into code instead of the agent prompt.

## License

[MIT](./LICENSE)
