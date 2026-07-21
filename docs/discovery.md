# Reddit/Shreddit discovery notes

`reddit-agent` uses Reddit's browser-facing Shreddit HTML surface. These endpoints are undocumented and may change without notice; the CLI treats unexpected media types or markup as failures rather than silently returning an incomplete corpus.

This is an implementation record, not permission to scrape. Reddit's current User Agreement, reviewed 2026-07-21, prohibits scraping without prior written consent unless another term or agreement permits it. Use these routes only when the operator has the required authorization and current terms allow the specific use.

## Implemented read surface

### Post page

```http
GET /r/{subreddit}/comments/{post_id}/{slug}/
Accept: text/html
```

Purpose:

- validate the requested post identity;
- parse post title, body, author, score, permalink, timestamp, and declared comment count;
- detect Reddit verification/login walls, solve the known lightweight JavaScript form when possible, and otherwise return a redacted retryable access failure.

### Comment-tree partial

```http
GET /svc/shreddit/comments/r/{subreddit}/{post_id}?sort={sort}&render-mode=partial
Accept: text/vnd.reddit.partial+html
```

Supported sorts:

```text
confidence, new, top, controversial, old, qa
```

The response contains `shreddit-comment`, `shreddit-comment-tree`, and continuation elements. A ranking view is not assumed to expose every stable comment object, so `--sort all` fetches every supported view and unions comments by `t1_` fullname.

### Continuation expansion

```http
POST /svc/shreddit/more-comments/{subreddit}/t3_{post_id}?sort={sort}&startingDepth={depth}
Content-Type: application/x-www-form-urlencoded
Accept: text/vnd.reddit.partial+html

cursor={opaque_cursor}
```

The exact relative continuation path and cursor are supplied by a `faceplate-partial.more-comments-partial` element. The client requires a canonical relative route whose subreddit, thread fullname, and sort match the active request. In addition to `sort` and `startingDepth`, it accepts Reddit's optional `commentParentPositions` and `commentPositionOffset` fields only after validating their cardinality and bounded nonnegative integer values. It rejects encoded/traversal variants, unknown or malformed query fields, and every redirect before another continuation request can be sent.

The expansion budget is shared across sorts. It counts these continuation POSTs first, then focused-comment GETs used to recover nested replies omitted from ranking feeds. Each sort can also issue one baseline post-page GET, one comment-tree GET, and at most one verification-challenge GET outside that budget; same-origin GET redirect chains stop before an eleventh redirect. Every response is independently byte-bounded, and all network work shares the command deadline.

The current read-only workflow does not accept Reddit credentials, preload authenticated cookies, send bearer tokens, vote, post, edit, delete, or moderate. Its in-memory cookie jar may return anonymous cookies that Reddit sets during the same bounded fetch or verification exchange; nothing is persisted.

## Parsed elements

### Post

```html
<shreddit-post
  id="t3_..."
  subreddit-name="..."
  post-title="..."
  author="..."
  score="..."
  comment-count="..."
  permalink="...">
```

### Comment

```html
<shreddit-comment
  thingid="t1_..."
  parentid="t1_...|t3_..."
  author="..."
  score="..."
  created="..."
  permalink="...">
```

Comment bodies are read from the comment's slotted rich-text content while nested child comments are skipped, preventing a parent body from absorbing reply text.

### Continuation

```html
<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/..."><input name="cursor" value="..."></faceplate-partial>
```

The parent comment, route, and opaque cursor are preserved so expanded comments can be attached to the correct branch. Comments and continuation markers also share one traversal sequence, so a continuation is expanded at its tree position before later siblings consume the comment budget.

## Completeness model

A corpus is not declared complete merely because one request succeeded. The client tracks:

- the largest declared total observed;
- unique stable comment IDs;
- unresolved continuation nodes;
- failed expansion requests;
- parentless/orphaned comments;
- request and comment budgets;
- the stop reason for each traversal.

For `--sort all`, completion additionally requires every constituent ranking traversal to end non-operationally partial and the cross-sort union to account for the declared corpus.

A fetch must observe a valid nonnegative declared total on the post or initial comment response. A continuation total can raise that value. Missing, malformed, or negative exposed totals fail closed as schema drift.

## Drift and failure behavior

The client rejects:

- non-Reddit input URLs, unsafe path segments, userinfo, and explicit ports;
- cross-origin or identity-mismatched continuation paths and every continuation redirect;
- unexpected response media types;
- empty or unrecognized Shreddit bodies, with login/verification walls classified separately as retryable access failures;
- post IDs or subreddit names that do not match the requested permalink;
- fragments with unproven identity, multiple comment trees, conflicting duplicate hierarchies, malformed continuation elements, mismatched depth, or unsafe/mismatched permalinks.

When Reddit exposes fewer comments than it declares after all continuations are exhausted, the result is stored with `complete: false` and `stop_reason: declared_count_mismatch`. Deleted, removed, moderated, or ranking-dependent objects may explain the gap; the CLI does not fabricate them.

## Updating the parser

When Reddit changes the markup:

1. Save a sanitized response fixture containing the smallest structure that reproduces the failure.
2. Add a failing parser/client regression test.
3. Make one targeted parser change.
4. Run `go test -race ./...`.
5. Exercise a bounded live fetch and reconcile declared, fetched, unresolved, failed, and orphan counts.

Never commit cookies, tokens, complete browser profiles, authenticated traffic logs, or private content.
