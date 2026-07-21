---
name: reddit-agent
description: Use when a user provides a Reddit post/comment URL or asks to explain, summarize, search, fact-check, or analyze opinions in a Reddit thread. Fetch complete cross-sort corpora, verify coverage, preserve reply context, reuse SQLite for follow-ups, and cite stable comment IDs.
license: MIT
metadata:
  hermes:
    tags: [reddit, social-media, research, comments, sentiment, cli]
    related_skills: [social-video-kb]
---

# Reddit Agent

## Use It For

- Reddit post or comment URLs
- Thread explanations, consensus, disagreement, or sentiment
- “Consider all comments” requests
- Follow-ups about arguments, themes, or individual comments

Do not use it for Reddit writes, broad subreddit monitoring, inaccessible private content, or claims that one thread represents Reddit or the public. Run it only when the operator's access is authorized under Reddit's current terms or a separate agreement; personal/research intent alone is not permission.

`reddit-agent` retrieves evidence; Hermes interprets it. Prefer it over generic web extraction or ad hoc Reddit JSON because it expands continuations, preserves hierarchy, unions ranking views, and persists the corpus.

## Discover the CLI

```bash
command -v reddit-agent
reddit-agent schema
reddit-agent schema thread.fetch
reddit-agent doctor
```

If the command is missing, report that clearly and install/build it before continuing. Do not invent flags. Stdout is one JSON object; stderr contains diagnostics.

## Full-Thread Workflow

### 1. Fetch once

```bash
reddit-agent thread fetch "$URL" \
  --sort all \
  --max-comments 5000 \
  --max-requests 200 \
  --timeout 2m \
  --limit 1
```

Use `--sort all` for corpus-wide questions. It unions `confidence`, `new`, `top`, `controversial`, `old`, and `qa` by stable comment ID. Use one sort only when ranking is part of the question.

`--limit 1` keeps stdout small; it does not limit the stored corpus.

Bounds are distinct: `--max-comments` limits the durable cross-sort union (1–5000); within each sort it counts a depth-first conversation prefix, including nested replies expanded inline before later siblings. `--max-requests` limits shared expansion requests (continuation POSTs plus focused-comment recovery GETs, 0–200), `--max-bytes` limits each decoded response, `--timeout` covers all network retrieval, and `--limit` limits only immediate comment objects. Baseline/challenge GETs are outside the expansion budget but remain byte- and deadline-bounded; use `schema thread.fetch` for their exact per-sort limits, defaults, and ranges.

### 2. Prove coverage

Require `data.sort: "all"`. A complete result has `ok: true`; an operational partial has exit `5`, `ok: false`, usable `data`, and an `error`. In either case inspect every completeness field:

```text
complete, stop_reason, declared_total, fetched_unique,
unresolved_more, failed_more, more_attempted, more_succeeded,
orphaned_comments, fetched_at
```

A fully accounted corpus normally reports:

```text
complete: true
stop_reason: exhausted_across_sorts
```

Completeness belongs to that snapshot. Active threads can gain comments later.

If incomplete:

- retry once with a justified larger budget when a bound was hit;
- never hide expansion, identity, orphan, or cross-sort failures;
- say “N accessible comments out of M declared”;
- never invent deleted or unavailable content.

Bound stops and `declared_count_mismatch` can exit `0` with `complete: false`. Transient/deadline operational failures exit `5` and are retryable; schema, permanent, unsafe-continuation, and orphan failures exit `5` and are not.

### 3. Read every stored comment

```bash
reddit-agent comments list "$THREAD_ID" --offset 0 --limit 200
```

Follow `data.output.next_offset` until absent. Verify:

```text
sum(page.returned) == page.total == completeness.fetched_unique
```

For large threads, analyze pages and maintain an ID/stance/theme ledger. Do not dump thousands of comments into one prompt.

### 4. Preserve conversation structure

Keep `id`, `parent_id`, `depth`, body, score, and permalink. Distinguish top-level reactions from replies; a rebuttal is not an independent endorsement. Preserve deleted/empty objects for tree integrity but infer no stance from them.

### 5. Analyze explicitly

Derive labels from the question. A useful default:

- supportive of the OP
- skeptical/corrective
- mixed/conditional
- meta/question/humor/off-topic
- deleted/empty

If reporting distributions, classify every inspected comment exactly once. Report raw counts and separate top-level from reply reactions when they differ. Scores show reception, not truth or stance.

Synthesize arguments, not just votes:

1. OP thesis and assumptions
2. Exact coverage
3. Dominant view and consensus strength
4. Best supporting arguments
5. Best skeptical/corrective arguments
6. Mixed or minority views
7. Unverified factual claims
8. Bottom-line interpretation

Say “commenters in this thread,” not “Reddit believes.”

### 6. Cite evidence

Use 6–10 representative IDs across camps:

```text
`t1_abc123` — “short verified quote”
```

Never cite an ID without checking its body and parent context.

## Fast Follow-Ups

Reuse SQLite instead of refetching:

```bash
reddit-agent status "$THREAD_ID"
reddit-agent thread show "$THREAD_ID" --limit 20
reddit-agent comments search "$THREAD_ID" 'open source' --limit 20
reddit-agent comment show t1_COMMENT_ID --replies 50
```

Refetch only when the user asks for latest reactions, the thread is absent, the previous fetch was incomplete, or freshness materially matters.

Search queries must be non-empty and at most 4096 UTF-8 bytes; search returns at most 200 results. `comment show` returns at most 200 direct replies.

For a focused comment URL, fetch the thread once, then use its `focus_comment_id` with `comment show`; explain ancestors and replies before widening to the whole thread.

## Errors

| Exit | Meaning |
|---:|---|
| 0 | Bounded operation fulfilled |
| 2 | Invalid arguments |
| 3 | Not found |
| 4 | Network failure |
| 5 | Partial operational result |
| 6 | Store failure |
| 7 | Upstream schema drift |
| 70 | Internal/output failure |

Parse the JSON error body. Retry only when `retryable: true`. Exit `5` includes a usable durable partial snapshot when trusted data was retrieved; disclose its limits. Public errors are redacted, so do not expect raw URLs, local paths, challenge tokens, or transport details.

## Common Traps

1. Calling one sort “all comments.”
2. Confusing stdout truncation with corpus incompleteness.
3. Trusting Reddit’s declared total without checking IDs, failures, continuations, and orphans.
4. Flattening replies into independent opinions.
5. Refetching every follow-up.
6. Treating scores as facts or sentiment labels.
7. Hiding missing comments or overstating representativeness.
8. Mixing stderr into saved JSON.

## Answer Shape

Lead with the conclusion, then cover the OP thesis, dominant view, strongest supporting and skeptical cases, mixed/minority views, and your read. End with: “Coverage: N unique comments inspected; complete/incomplete against M declared.” Keep retrieval mechanics to that line unless a failure affects the answer.
