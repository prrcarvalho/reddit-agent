package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
	"github.com/prrcarvalho/reddit-agent/internal/shreddit"
)

const chromeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36"

var (
	challengeSeed    = regexp.MustCompile(`\)\("([0-9a-fA-F]+)"\)`)
	challengeToken   = regexp.MustCompile(`(?i)name=["']token["'][^>]*value=["']([^"']+)["']`)
	challengeField   = regexp.MustCompile(`(?i)name=["']js_challenge["']`)
	challengeMarker  = regexp.MustCompile(`(?i)js_challenge`)
	loginAction      = regexp.MustCompile(`(?i)\baction\s*=\s*["']?/login(?:["'\s>/?]|$)`)
	loginUsername    = regexp.MustCompile(`(?i)\bname\s*=\s*["']?username(?:["'\s>]|$)`)
	loginPassword    = regexp.MustCompile(`(?i)\bname\s*=\s*["']?password(?:["'\s>]|$)`)
	continuationPath = regexp.MustCompile(`^/svc/shreddit/more-comments/([A-Za-z0-9_]+)/(t3_[a-z0-9]+)$`)

	ErrUnsafeContinuation = errors.New("unsafe continuation")
	ErrUpstreamSchema     = errors.New("upstream schema drift")
	ErrPermanent          = errors.New("non-retryable fetch failure")
	errTransientAccess    = errors.New("transient Reddit access response")
)

func IsRetryable(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrUnsafeContinuation) && !errors.Is(err, ErrUpstreamSchema) && !errors.Is(err, ErrPermanent)
}

func IsSchemaError(err error) bool {
	return errors.Is(err, ErrUpstreamSchema)
}

type requestBudget struct {
	remaining int
}

type safeWrappedError struct {
	message string
	cause   error
}

func (e safeWrappedError) Error() string { return e.message }
func (e safeWrappedError) Unwrap() error { return e.cause }

func (b *requestBudget) take() bool {
	if b == nil || b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

type Options struct {
	BaseURL     string
	Timeout     time.Duration
	MaxComments int
	MaxRequests int
	MaxBytes    int64
}

type Client struct {
	base        *url.URL
	http        *http.Client
	initErr     error
	maxComments int
	maxRequests int
	maxBytes    int64
}

func New(opts Options) *Client {
	if opts.BaseURL == "" {
		opts.BaseURL = "https://www.reddit.com"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.MaxComments <= 0 {
		opts.MaxComments = 200
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 8 << 20
	}
	base, err := url.Parse(opts.BaseURL)
	if err == nil && (base.Scheme != "http" && base.Scheme != "https" || base.Host == "" || base.User != nil || base.Opaque != "") {
		err = fmt.Errorf("invalid base URL")
	}
	jar, _ := cookiejar.New(nil)
	httpClient := &http.Client{Timeout: opts.Timeout, Jar: jar}
	if err == nil {
		httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			// A continuation POST is allowlisted only at its original route.
			// Return its first redirect response without following it so do()
			// can classify every 3xx destination, including cross-origin ones,
			// as an unsafe continuation.
			if len(via) > 0 && via[0].Method == http.MethodPost {
				return http.ErrUseLastResponse
			}
			if !sameOrigin(base, req.URL) {
				return fmt.Errorf("%w: refusing cross-origin redirect", ErrPermanent)
			}
			if len(via) >= 10 {
				return fmt.Errorf("%w: stopped after 10 redirects", ErrPermanent)
			}
			return nil
		}
	}
	if err != nil {
		err = fmt.Errorf("%w: invalid base URL", ErrPermanent)
	}
	return &Client{
		base:        base,
		http:        httpClient,
		initErr:     err,
		maxComments: opts.MaxComments,
		maxRequests: opts.MaxRequests,
		maxBytes:    opts.MaxBytes,
	}
}

func (c *Client) FetchAll(ctx context.Context, ref redditurl.Reference, sorts []string) (model.Snapshot, error) {
	if len(sorts) == 0 {
		return model.Snapshot{}, fmt.Errorf("fetch across sorts: no sorts requested")
	}

	var combined model.Snapshot
	seen := make(map[string]model.Comment)
	declaredTotal := 0
	allOperationallyExhausted := true
	budget := &requestBudget{remaining: c.maxRequests}
	constituentStops := make(map[string]bool)
	completedSorts := 0
	unionTruncated := false
	for _, sort := range sorts {
		snap, err := c.fetch(ctx, ref, sort, budget)
		if err != nil {
			if completedSorts == 0 {
				return model.Snapshot{}, fmt.Errorf("fetch sort failed: %w", err)
			}
			finalizeCombined(&combined, ref.ThreadID, declaredTotal)
			combined.Completeness.Complete = false
			combined.Completeness.StopReason = failureAcrossSortsReason(err, constituentStops, combined.Completeness.OrphanedComments)
			return combined, nil
		}
		if completedSorts == 0 {
			combined = snap
			combined.Comments = nil
			combined.Completeness = model.Completeness{}
			combined.FetchedAt = time.Now().UTC()
		}
		if err := validateCommentBatch(seen, snap.Comments); err != nil {
			if completedSorts == 0 {
				return model.Snapshot{}, fmt.Errorf("%w: conflicting comment identity", ErrUpstreamSchema)
			}
			finalizeCombined(&combined, ref.ThreadID, declaredTotal)
			combined.Completeness.Complete = false
			combined.Completeness.StopReason = "schema_failure_across_sorts"
			return combined, nil
		}
		completedSorts++
		if snap.Completeness.DeclaredTotal > declaredTotal {
			declaredTotal = snap.Completeness.DeclaredTotal
		}
		prospectiveUnique := len(seen)
		for _, comment := range snap.Comments {
			if _, exists := seen[comment.ID]; !exists {
				prospectiveUnique++
			}
		}
		if prospectiveUnique > declaredTotal {
			if completedSorts == 1 {
				return model.Snapshot{}, fmt.Errorf("%w: fetched comment identities exceed the declared total", ErrUpstreamSchema)
			}
			finalizeCombined(&combined, ref.ThreadID, declaredTotal)
			combined.Completeness.Complete = false
			combined.Completeness.StopReason = "schema_failure_across_sorts"
			return combined, nil
		}
		constituentStops[snap.Completeness.StopReason] = true
		operationallyExhausted := (snap.Completeness.StopReason == "exhausted" || snap.Completeness.StopReason == "declared_count_mismatch") &&
			snap.Completeness.UnresolvedMore == 0 && snap.Completeness.FailedMore == 0
		if !operationallyExhausted {
			allOperationallyExhausted = false
		}
		combined.Completeness.UnresolvedMore += snap.Completeness.UnresolvedMore
		combined.Completeness.FailedMore += snap.Completeness.FailedMore
		combined.Completeness.MoreAttempted += snap.Completeness.MoreAttempted
		combined.Completeness.MoreSucceeded += snap.Completeness.MoreSucceeded
		for _, comment := range snap.Comments {
			if _, exists := seen[comment.ID]; exists {
				continue
			}
			if len(combined.Comments) >= c.maxComments {
				unionTruncated = true
				continue
			}
			seen[comment.ID] = comment
			comment.Order = len(combined.Comments)
			combined.Comments = append(combined.Comments, comment)
		}
	}
	if !unionTruncated && len(combined.Comments) < declaredTotal {
		recoveryTruncated := c.recoverFocusedReplies(ctx, ref, &combined, seen, budget, declaredTotal)
		unionTruncated = unionTruncated || recoveryTruncated
	}

	finalizeCombined(&combined, ref.ThreadID, declaredTotal)
	combined.Completeness.Complete = !unionTruncated && allOperationallyExhausted && len(combined.Comments) >= declaredTotal && combined.Completeness.OrphanedComments == 0
	switch {
	case combined.Completeness.Complete:
		combined.Completeness.StopReason = "exhausted_across_sorts"
	case constituentStops["unsafe_continuation"]:
		combined.Completeness.StopReason = "unsafe_continuation_across_sorts"
	case constituentStops["expansion_schema"]:
		combined.Completeness.StopReason = "expansion_schema_across_sorts"
	case constituentStops["expansion_permanent"]:
		combined.Completeness.StopReason = "expansion_permanent_across_sorts"
	case constituentStops["deadline"]:
		combined.Completeness.StopReason = "deadline_across_sorts"
	case constituentStops["expansion_transient"]:
		combined.Completeness.StopReason = "expansion_transient_across_sorts"
	case combined.Completeness.OrphanedComments > 0:
		combined.Completeness.StopReason = "orphaned_comments_across_sorts"
	case unionTruncated || constituentStops["max_comments"] || len(combined.Comments) >= c.maxComments && len(combined.Comments) < declaredTotal:
		combined.Completeness.StopReason = "max_comments_across_sorts"
	case constituentStops["max_requests"]:
		combined.Completeness.StopReason = "max_requests_across_sorts"
	case !allOperationallyExhausted:
		combined.Completeness.StopReason = "partial_across_sorts"
	default:
		combined.Completeness.StopReason = "declared_count_mismatch"
	}
	return combined, nil
}

func (c *Client) recoverFocusedReplies(ctx context.Context, ref redditurl.Reference, combined *model.Snapshot, seen map[string]model.Comment, budget *requestBudget, declaredTotal int) bool {
	candidates := append([]model.Comment(nil), combined.Comments...)
	for i := 0; i < len(candidates) && len(combined.Comments) < declaredTotal; i++ {
		if err := ctx.Err(); err != nil || !budget.take() {
			break
		}
		page, err := c.fetchFocusedPage(ctx, ref, candidates[i].ID)
		if err != nil {
			continue
		}
		if !rebaseFocusedResult(&page, candidates[i]) {
			continue
		}
		if err := validateCommentBatch(seen, page.Comments); err != nil {
			continue
		}
		if uniqueAfterAppend(seen, page.Comments) > declaredTotal {
			continue
		}
		for _, comment := range page.Comments {
			if _, exists := seen[comment.ID]; exists {
				continue
			}
			if len(combined.Comments) >= c.maxComments {
				return true
			}
			seen[comment.ID] = comment
			combined.Comments = append(combined.Comments, comment)
			candidates = append(candidates, comment)
		}
	}
	return false
}

func (c *Client) fetchFocusedPage(ctx context.Context, ref redditurl.Reference, commentID string) (model.ParseResult, error) {
	pageURL, err := focusedPageURL(ref.CanonicalURL, commentID)
	if err != nil {
		return model.ParseResult{}, fmt.Errorf("%w: invalid focused comment URL", ErrUpstreamSchema)
	}
	pageBody, err := c.get(ctx, resolve(c.base, pageURL.RequestURI()), "text/html")
	if err != nil {
		return model.ParseResult{}, err
	}
	if isVerificationWall(pageBody) {
		if !isChallenge(pageBody) {
			return model.ParseResult{}, fmt.Errorf("%w: unsupported Reddit verification challenge", errTransientAccess)
		}
		pageBody, err = c.solveChallenge(ctx, pageURL.EscapedPath(), pageBody)
		if err != nil {
			return model.ParseResult{}, err
		}
	}
	if err := validateShredditBody(pageBody); err != nil {
		return model.ParseResult{}, schemaError("validate focused page", err)
	}
	page, err := shreddit.ParsePage(bytes.NewReader(pageBody), "https://www.reddit.com")
	if err != nil {
		return model.ParseResult{}, fmt.Errorf("%w: parse focused page: %v", ErrUpstreamSchema, err)
	}
	if !strings.EqualFold(page.Post.ID, ref.ThreadID) || !strings.EqualFold(page.Post.Subreddit, ref.Subreddit) {
		return model.ParseResult{}, fmt.Errorf("%w: focused page identity mismatch", ErrUpstreamSchema)
	}
	if len(page.Comments) == 0 || page.Comments[0].ID != commentID {
		return model.ParseResult{}, fmt.Errorf("%w: focused comment missing from focused page", ErrUpstreamSchema)
	}
	return page, nil
}

func rebaseFocusedResult(page *model.ParseResult, focus model.Comment) bool {
	if page == nil || len(page.Comments) == 0 || page.Comments[0].ID != focus.ID || page.Comments[0].ParentID != focus.ParentID {
		return false
	}
	delta := focus.Depth - page.Comments[0].Depth
	rebaseDepth := func(depth int) (int, bool) {
		depth += delta
		return depth, depth >= 0 && depth <= 10000
	}
	for i := range page.Comments {
		depth, ok := rebaseDepth(page.Comments[i].Depth)
		if !ok {
			return false
		}
		page.Comments[i].Depth = depth
	}
	for i := range page.Placeholders {
		depth, ok := rebaseDepth(page.Placeholders[i].Depth)
		if !ok {
			return false
		}
		page.Placeholders[i].Depth = depth
	}
	for _, item := range page.Traversal {
		if item.Comment != nil {
			depth, ok := rebaseDepth(item.Comment.Depth)
			if !ok {
				return false
			}
			item.Comment.Depth = depth
		}
		if item.Placeholder != nil {
			depth, ok := rebaseDepth(item.Placeholder.Depth)
			if !ok {
				return false
			}
			item.Placeholder.Depth = depth
		}
	}
	return true
}

func focusedPageURL(canonicalURL, commentID string) (*url.URL, error) {
	pageURL, err := url.Parse(canonicalURL)
	if err != nil {
		return nil, err
	}
	if commentID == "" {
		return pageURL, nil
	}
	if !strings.HasPrefix(commentID, "t1_") || len(commentID) <= len("t1_") {
		return nil, fmt.Errorf("invalid focused comment identity")
	}
	commentBase36 := strings.TrimPrefix(commentID, "t1_")
	for _, r := range commentBase36 {
		if r < '0' || r > '9' && r < 'a' || r > 'z' {
			return nil, fmt.Errorf("invalid focused comment identity")
		}
	}
	parts := strings.Split(strings.Trim(pageURL.Path, "/"), "/")
	if len(parts) != 5 || !strings.EqualFold(parts[0], "r") || !strings.EqualFold(parts[2], "comments") {
		return nil, fmt.Errorf("invalid canonical post path")
	}
	pageURL.Path = "/" + strings.Join(parts[:4], "/") + "/comment/" + commentBase36 + "/"
	pageURL.RawPath = ""
	return pageURL, nil
}

func finalizeCombined(combined *model.Snapshot, threadID string, declaredTotal int) {
	combined.Comments = orderCommentTree(threadID, combined.Comments)
	combined.Sort = "all"
	combined.Completeness.DeclaredTotal = declaredTotal
	combined.Completeness.FetchedUnique = len(combined.Comments)
	combined.Completeness.OrphanedComments = countOrphans(threadID, combined.Comments)
}

func orderCommentTree(threadID string, comments []model.Comment) []model.Comment {
	children := make(map[string][]model.Comment, len(comments))
	for _, comment := range comments {
		children[comment.ParentID] = append(children[comment.ParentID], comment)
	}

	ordered := make([]model.Comment, 0, len(comments))
	emitted := make(map[string]bool, len(comments))
	var appendBranch func(string)
	appendBranch = func(parentID string) {
		for _, comment := range children[parentID] {
			if emitted[comment.ID] {
				continue
			}
			emitted[comment.ID] = true
			comment.Order = len(ordered)
			ordered = append(ordered, comment)
			appendBranch(comment.ID)
		}
	}

	appendBranch(threadID)
	for _, comment := range comments {
		if emitted[comment.ID] {
			continue
		}
		emitted[comment.ID] = true
		comment.Order = len(ordered)
		ordered = append(ordered, comment)
		appendBranch(comment.ID)
	}
	return ordered
}

func failureAcrossSortsReason(err error, constituentStops map[string]bool, orphaned int) string {
	// Preserve the strongest failure observed anywhere in the cross-sort
	// operation. In particular, a later transient request failure must not
	// turn an earlier fail-closed result into a retryable one.
	switch {
	case errors.Is(err, ErrUnsafeContinuation), constituentStops["unsafe_continuation"]:
		return "unsafe_continuation_across_sorts"
	case errors.Is(err, ErrUpstreamSchema):
		return "schema_failure_across_sorts"
	case constituentStops["expansion_schema"]:
		return "expansion_schema_across_sorts"
	case errors.Is(err, ErrPermanent), errors.Is(err, context.Canceled):
		return "permanent_failure_across_sorts"
	case constituentStops["expansion_permanent"]:
		return "expansion_permanent_across_sorts"
	case orphaned > 0:
		return "orphaned_comments_across_sorts"
	case errors.Is(err, context.DeadlineExceeded), constituentStops["deadline"]:
		return "deadline_across_sorts"
	case constituentStops["expansion_transient"]:
		return "expansion_transient_across_sorts"
	default:
		return "transient_failure_across_sorts"
	}
}

func (c *Client) Fetch(ctx context.Context, ref redditurl.Reference, sort string) (model.Snapshot, error) {
	return c.fetch(ctx, ref, sort, &requestBudget{remaining: c.maxRequests})
}

func (c *Client) fetch(ctx context.Context, ref redditurl.Reference, sort string, budget *requestBudget) (model.Snapshot, error) {
	if c.initErr != nil {
		return model.Snapshot{}, fmt.Errorf("configure client: %w", c.initErr)
	}
	validatedRef, err := redditurl.Parse(ref.CanonicalURL)
	if err != nil || !strings.EqualFold(validatedRef.ThreadID, ref.ThreadID) || !strings.EqualFold(validatedRef.Subreddit, ref.Subreddit) {
		return model.Snapshot{}, fmt.Errorf("%w: invalid Reddit reference", ErrPermanent)
	}
	sort = strings.ToLower(sort)
	if !validSort(sort) {
		return model.Snapshot{}, fmt.Errorf("%w: invalid comment sort", ErrPermanent)
	}
	started := time.Now().UTC()
	pagePath, err := focusedPageURL(validatedRef.CanonicalURL, ref.FocusCommentID)
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("%w: parse canonical post URL: %v", ErrPermanent, err)
	}
	pageBody, err := c.get(ctx, resolve(c.base, pagePath.RequestURI()), "text/html")
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("fetch post page: %w", err)
	}
	if isVerificationWall(pageBody) {
		if !isChallenge(pageBody) {
			return model.Snapshot{}, fmt.Errorf("%w: unsupported Reddit verification challenge", errTransientAccess)
		}
		pageBody, err = c.solveChallenge(ctx, pagePath.EscapedPath(), pageBody)
		if err != nil {
			return model.Snapshot{}, err
		}
	}
	if err := validateShredditBody(pageBody); err != nil {
		return model.Snapshot{}, schemaError("validate post page", err)
	}
	pageResult, err := shreddit.ParsePage(bytes.NewReader(pageBody), "https://www.reddit.com")
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("%w: parse post page: %v", ErrUpstreamSchema, err)
	}
	if !strings.EqualFold(pageResult.Post.ID, ref.ThreadID) || !strings.EqualFold(pageResult.Post.Subreddit, ref.Subreddit) {
		return model.Snapshot{}, fmt.Errorf("%w: post identity mismatch: requested %s in r/%s, fetched %s in r/%s", ErrUpstreamSchema,
			ref.ThreadID, ref.Subreddit, pageResult.Post.ID, pageResult.Post.Subreddit)
	}

	commentsPath := fmt.Sprintf("/svc/shreddit/comments/r/%s/%s?sort=%s&render-mode=partial",
		url.PathEscape(ref.Subreddit), url.PathEscape(ref.PostID), url.QueryEscape(strings.ToLower(sort)))
	commentsBody, commentsErr := c.get(ctx, resolve(c.base, commentsPath), "text/vnd.reddit.partial+html")
	initial := pageResult
	if commentsErr == nil {
		if err = validateShredditBody(commentsBody); err == nil {
			initial, err = shreddit.ParseFragmentFor(bytes.NewReader(commentsBody), ref.ThreadID, ref.Subreddit, ref.ThreadID, 0, "https://www.reddit.com")
			if initial.DeclaredTotal < pageResult.DeclaredTotal {
				initial.DeclaredTotal = pageResult.DeclaredTotal
			}
			initial.DeclaredTotalKnown = initial.DeclaredTotalKnown || pageResult.DeclaredTotalKnown
		}
		if err != nil {
			commentsErr = schemaError("parse comments endpoint", err)
		}
	}
	if commentsErr != nil {
		return model.Snapshot{}, fmt.Errorf("fetch comment tree: %w", commentsErr)
	}
	initialIDs := make(map[string]model.Comment, len(initial.Comments))
	for _, comment := range initial.Comments {
		initialIDs[comment.ID] = comment
	}
	if focus, exists := initialIDs[ref.FocusCommentID]; ref.FocusCommentID != "" && exists {
		if !rebaseFocusedResult(&pageResult, focus) {
			return model.Snapshot{}, fmt.Errorf("%w: invalid focused-page context", ErrUpstreamSchema)
		}
	}
	if err := validateCommentBatch(initialIDs, pageResult.Comments); err != nil {
		return model.Snapshot{}, fmt.Errorf("%w: conflicting page and comment-tree identity", ErrUpstreamSchema)
	}
	for _, item := range pageResult.Traversal {
		if item.Comment == nil {
			continue
		}
		comment := *item.Comment
		if _, exists := initialIDs[comment.ID]; exists {
			continue
		}
		initialIDs[comment.ID] = comment
		initial.Comments = append(initial.Comments, comment)
		initial.Traversal = append(initial.Traversal, model.TraversalItem{Comment: &comment})
	}
	if !initial.DeclaredTotalKnown {
		return model.Snapshot{}, fmt.Errorf("%w: no valid declared comment total", ErrUpstreamSchema)
	}
	if uniqueCommentCount(initial.Comments) > initial.DeclaredTotal {
		return model.Snapshot{}, fmt.Errorf("%w: initial comments exceed the declared total", ErrUpstreamSchema)
	}

	known := make(map[string]model.Comment, len(initial.Comments))
	if err := validateCommentBatch(known, initial.Comments); err != nil {
		return model.Snapshot{}, fmt.Errorf("%w: conflicting comment identity", ErrUpstreamSchema)
	}
	for _, comment := range initial.Comments {
		known[comment.ID] = comment
	}
	comments := make([]model.Comment, 0, min(len(initial.Comments), c.maxComments))
	emitted := make(map[string]bool, min(len(initial.Comments), c.maxComments))
	pending := append([]model.TraversalItem(nil), initial.Traversal...)
	seenPlaceholder := make(map[string]bool)
	for _, p := range initial.Placeholders {
		key := placeholderKey(p)
		if seenPlaceholder[key] {
			return model.Snapshot{}, fmt.Errorf("%w: repeated initial continuation", ErrUpstreamSchema)
		}
		seenPlaceholder[key] = true
	}

	manifest := model.Completeness{DeclaredTotal: initial.DeclaredTotal}
	stopReason := "exhausted"
	failedPlaceholders := 0
	schemaFailed := false
	for len(pending) > 0 && stopReason == "exhausted" {
		item := pending[0]
		pending = pending[1:]
		if item.Comment != nil {
			comment := *item.Comment
			if emitted[comment.ID] {
				continue
			}
			if len(comments) >= c.maxComments {
				pending = append([]model.TraversalItem{item}, pending...)
				stopReason = "max_comments"
				break
			}
			comment.Order = len(comments)
			comments = append(comments, comment)
			emitted[comment.ID] = true
			if len(comments) >= c.maxComments && (len(pending) > 0 || manifest.DeclaredTotal > len(comments)) {
				stopReason = "max_comments"
			}
			continue
		}
		if item.Placeholder == nil {
			return model.Snapshot{}, fmt.Errorf("%w: invalid empty traversal item", ErrUpstreamSchema)
		}
		if len(comments) >= c.maxComments {
			pending = append([]model.TraversalItem{item}, pending...)
			stopReason = "max_comments"
			break
		}
		if err := ctx.Err(); err != nil {
			pending = append([]model.TraversalItem{item}, pending...)
			stopReason = expansionStopReason(ctx, err)
			break
		}
		if !budget.take() {
			pending = append([]model.TraversalItem{item}, pending...)
			stopReason = "max_requests"
			break
		}
		placeholder := *item.Placeholder
		manifest.MoreAttempted++
		body, err := c.postMore(ctx, placeholder, ref.CanonicalURL, ref.Subreddit, ref.ThreadID, sort)
		if err != nil {
			manifest.FailedMore++
			if expansionStopReason(ctx, err) == "expansion_schema" {
				failedPlaceholders++
				schemaFailed = true
				continue
			}
			pending = append([]model.TraversalItem{item}, pending...)
			stopReason = expansionStopReason(ctx, err)
			break
		}
		if err := validateShredditBody(body); err != nil {
			manifest.FailedMore++
			wrapped := schemaError("validate continuation", err)
			if expansionStopReason(ctx, wrapped) == "expansion_schema" {
				failedPlaceholders++
				schemaFailed = true
				continue
			}
			pending = append([]model.TraversalItem{item}, pending...)
			stopReason = expansionStopReason(ctx, wrapped)
			break
		}
		parsed, err := shreddit.ParseFragmentFor(bytes.NewReader(body), ref.ThreadID, ref.Subreddit, placeholder.ParentID, placeholder.Depth, "https://www.reddit.com")
		if err != nil {
			manifest.FailedMore++
			failedPlaceholders++
			schemaFailed = true
			continue
		}
		if parsed.DeclaredTotalKnown && parsed.DeclaredTotal > manifest.DeclaredTotal {
			manifest.DeclaredTotal = parsed.DeclaredTotal
		}
		if hasRepeatedPlaceholder(seenPlaceholder, parsed.Placeholders) || uniqueAfterAppend(known, parsed.Comments) > manifest.DeclaredTotal || validateCommentBatch(known, parsed.Comments) != nil {
			manifest.FailedMore++
			failedPlaceholders++
			schemaFailed = true
			continue
		}
		for _, comment := range parsed.Comments {
			known[comment.ID] = comment
		}
		manifest.MoreSucceeded++
		for _, next := range parsed.Placeholders {
			key := placeholderKey(next)
			if !seenPlaceholder[key] {
				seenPlaceholder[key] = true
			}
		}
		pending = append(append([]model.TraversalItem(nil), parsed.Traversal...), pending...)
	}

	comments = orderCommentTree(ref.ThreadID, comments)
	manifest.FetchedUnique = len(comments)
	manifest.UnresolvedMore = failedPlaceholders + unresolvedTraversalPlaceholders(pending)
	manifest.OrphanedComments = countOrphans(ref.ThreadID, comments)
	if stopReason == "exhausted" && schemaFailed {
		stopReason = "expansion_schema"
	}
	if stopReason == "exhausted" && manifest.UnresolvedMore == 0 {
		if manifest.DeclaredTotal > 0 && manifest.FetchedUnique < manifest.DeclaredTotal {
			stopReason = "declared_count_mismatch"
		} else if manifest.OrphanedComments > 0 {
			stopReason = "orphaned_comments"
		} else {
			manifest.Complete = true
		}
	}
	manifest.StopReason = stopReason
	return model.Snapshot{
		Post:           pageResult.Post,
		Comments:       comments,
		SourceURL:      ref.CanonicalURL,
		Sort:           strings.ToLower(sort),
		FetchedAt:      started,
		FocusCommentID: ref.FocusCommentID,
		Completeness:   manifest,
	}, nil
}

func unresolvedTraversalPlaceholders(items []model.TraversalItem) int {
	count := 0
	for _, item := range items {
		if item.Placeholder != nil {
			count++
		}
	}
	return count
}

func placeholderKey(p model.Placeholder) string {
	return p.ParentID + "\x00" + p.Path + "\x00" + p.Cursor + "\x00" + strconv.Itoa(p.Depth)
}

func hasRepeatedPlaceholder(seen map[string]bool, items []model.Placeholder) bool {
	batch := make(map[string]bool, len(items))
	for _, item := range items {
		key := placeholderKey(item)
		if seen[key] || batch[key] {
			return true
		}
		batch[key] = true
	}
	return false
}

func uniqueCommentCount(items []model.Comment) int {
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		seen[item.ID] = true
	}
	return len(seen)
}

func uniqueAfterAppend(existing map[string]model.Comment, items []model.Comment) int {
	seen := make(map[string]bool, len(existing)+len(items))
	for id := range existing {
		seen[id] = true
	}
	for _, item := range items {
		seen[item.ID] = true
	}
	return len(seen)
}

func validateCommentBatch(existing map[string]model.Comment, items []model.Comment) error {
	batch := make(map[string]model.Comment, len(items))
	for _, item := range items {
		if prior, ok := existing[item.ID]; ok && !sameCommentIdentity(prior, item) {
			return fmt.Errorf("comment identity conflict")
		}
		if prior, ok := batch[item.ID]; ok && !sameCommentIdentity(prior, item) {
			return fmt.Errorf("comment identity conflict")
		}
		batch[item.ID] = item
	}
	return nil
}

func sameCommentIdentity(a, b model.Comment) bool {
	if a.ID != b.ID || a.ThreadID != b.ThreadID || a.ParentID != b.ParentID || a.Depth != b.Depth {
		return false
	}
	return a.Permalink == "" || b.Permalink == "" || a.Permalink == b.Permalink
}

func (c *Client) get(ctx context.Context, rawURL, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", chromeUA)
	req.Header.Set("Accept", accept)
	return c.do(req, accept)
}

func (c *Client) postMore(ctx context.Context, p model.Placeholder, referer, subreddit, threadID, sort string) ([]byte, error) {
	if c.initErr != nil {
		return nil, fmt.Errorf("configure client: %w", c.initErr)
	}
	if p.Cursor == "" {
		return nil, fmt.Errorf("%w: continuation cursor is empty", ErrUnsafeContinuation)
	}
	ref, err := url.ParseRequestURI(p.Path)
	if err != nil || ref == nil {
		return nil, fmt.Errorf("%w: refusing noncanonical continuation path", ErrUnsafeContinuation)
	}
	pathOnly := strings.SplitN(p.Path, "?", 2)[0]
	matches := continuationPath.FindStringSubmatch(ref.Path)
	if ref.IsAbs() || ref.Host != "" || ref.User != nil || ref.Fragment != "" || ref.RawPath != "" || ref.Path != pathOnly || len(matches) != 3 || !validContinuationQuery(ref.Query()) {
		return nil, fmt.Errorf("%w: refusing noncanonical continuation path", ErrUnsafeContinuation)
	}
	if !strings.EqualFold(matches[1], subreddit) || matches[2] != strings.ToLower(threadID) || !strings.EqualFold(ref.Query().Get("sort"), sort) {
		return nil, fmt.Errorf("%w: continuation identity does not match the active request", ErrUnsafeContinuation)
	}
	depth, _ := strconv.Atoi(ref.Query().Get("startingDepth"))
	if p.Depth < 0 || depth != p.Depth {
		return nil, fmt.Errorf("%w: continuation depth does not match the reconstructed branch", ErrUnsafeContinuation)
	}
	target := c.base.ResolveReference(ref)
	if !sameOrigin(c.base, target) || target.Path != ref.Path {
		return nil, fmt.Errorf("%w: continuation escaped the allowed origin or route", ErrUnsafeContinuation)
	}
	form := url.Values{"cursor": {p.Cursor}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, safeWrappedError{message: "build Reddit continuation request failed", cause: err}
	}
	req.Header.Set("User-Agent", chromeUA)
	req.Header.Set("Accept", "text/vnd.reddit.partial+html")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", referer)
	return c.do(req, "text/vnd.reddit.partial+html")
}

func validContinuationQuery(q url.Values) bool {
	if len(q["sort"]) != 1 || len(q["startingDepth"]) != 1 {
		return false
	}
	for key, values := range q {
		switch key {
		case "sort", "startingDepth", "commentParentPositions", "commentPositionOffset":
			if len(values) != 1 {
				return false
			}
		default:
			return false
		}
	}
	if !validSort(q.Get("sort")) {
		return false
	}
	depth, err := strconv.Atoi(q.Get("startingDepth"))
	if err != nil || depth < 0 || depth > 10000 {
		return false
	}
	positions, hasPositions := q["commentParentPositions"]
	if hasPositions {
		parts := strings.Split(positions[0], ",")
		if depth == 0 || len(parts) != depth {
			return false
		}
		for _, part := range parts {
			position, err := strconv.Atoi(part)
			if err != nil || position < 0 || position > 10000 {
				return false
			}
		}
	}
	if offsets, hasOffset := q["commentPositionOffset"]; hasOffset {
		if !hasPositions {
			return false
		}
		offset, err := strconv.Atoi(offsets[0])
		if err != nil || offset < 0 || offset > 10000 {
			return false
		}
	}
	return true
}

func validSort(sort string) bool {
	switch strings.ToLower(sort) {
	case "confidence", "new", "top", "controversial", "old", "qa":
		return true
	default:
		return false
	}
}

func expansionStopReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, ErrUnsafeContinuation):
		return "unsafe_continuation"
	case errors.Is(err, ErrUpstreamSchema):
		return "expansion_schema"
	case errors.Is(err, ErrPermanent), errors.Is(err, context.Canceled):
		return "expansion_permanent"
	default:
		return "expansion_transient"
	}
}

func (c *Client) do(req *http.Request, expectedMediaType string) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, safeWrappedError{message: "Reddit request failed", cause: err}
	}
	defer resp.Body.Close()
	// Continuations are never redirectable. Classify the status before
	// examining an attacker-controlled redirect body so neither wall-shaped
	// nor oversized content can downgrade this fail-closed outcome.
	if req.Method == http.MethodPost && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("%w: continuation returned HTTP %d", ErrUnsafeContinuation, resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, c.maxBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > c.maxBytes {
		return nil, fmt.Errorf("%w: response exceeded %d bytes", ErrPermanent, c.maxBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if isVerificationWall(body) {
			mediaType, _, mediaErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			challengeStatus := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
			if challengeStatus && req.Method == http.MethodGet && expectedMediaType == "text/html" && isChallenge(body) && mediaErr == nil && strings.EqualFold(mediaType, expectedMediaType) {
				return body, nil
			}
			return nil, fmt.Errorf("%w: Reddit verification response", errTransientAccess)
		}
		if isLoginWall(body) {
			return nil, fmt.Errorf("%w: unexpected Reddit login response", errTransientAccess)
		}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: Reddit returned HTTP %d", ErrPermanent, resp.StatusCode)
		}
		return nil, fmt.Errorf("Reddit returned HTTP %d", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, expectedMediaType) {
		return nil, fmt.Errorf("%w: unexpected Content-Type %q; expected %s", ErrUpstreamSchema, resp.Header.Get("Content-Type"), expectedMediaType)
	}
	return body, nil
}

func (c *Client) solveChallenge(ctx context.Context, path string, body []byte) ([]byte, error) {
	seed := challengeSeed.FindSubmatch(body)
	token := challengeToken.FindSubmatch(body)
	if len(seed) != 2 || len(token) != 2 {
		return nil, fmt.Errorf("unsupported Reddit verification challenge")
	}
	q := url.Values{
		"solution":     {string(seed[1]) + string(seed[1])},
		"js_challenge": {"1"},
		"token":        {string(token[1])},
		"jsc_orig_r":   {""},
	}
	return c.get(ctx, resolve(c.base, path+"?"+q.Encode()), "text/html")
}

func isChallenge(body []byte) bool {
	return isVerificationWall(body) && challengeField.Match(body) && challengeSeed.Match(body) && challengeToken.Match(body)

}

func isVerificationWall(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "please wait for verification") && challengeMarker.Match(body)
}

func resolve(base *url.URL, path string) string {
	ref, err := url.Parse(path)
	if err != nil {
		return path
	}
	return base.ResolveReference(ref).String()
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || a.User != nil || b.User != nil || a.Opaque != "" || b.Opaque != "" || !strings.EqualFold(a.Scheme, b.Scheme) || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		if strings.EqualFold(u.Scheme, "http") {
			return "80"
		}
		return ""
	}
	return port(a) == port(b)
}

func validateShredditBody(body []byte) error {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return fmt.Errorf("empty Shreddit response")
	}
	lower := strings.ToLower(trimmed)
	if isVerificationWall(body) {
		return fmt.Errorf("%w: unresolved Reddit verification challenge", errTransientAccess)
	}
	if isLoginWall(body) {
		return fmt.Errorf("%w: unexpected Reddit login response", errTransientAccess)
	}
	if !strings.Contains(lower, "<shreddit-") && !strings.Contains(lower, "<faceplate-partial") {
		return fmt.Errorf("unrecognized Shreddit response")
	}
	return nil
}

func isLoginWall(body []byte) bool {
	return loginAction.Match(body) || loginPassword.Match(body) && loginUsername.Match(body)
}

func schemaError(operation string, err error) error {
	if errors.Is(err, errTransientAccess) {
		return fmt.Errorf("%s: %w", operation, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrUpstreamSchema, operation, err)
}

func countOrphans(threadID string, comments []model.Comment) int {
	ids := make(map[string]bool, len(comments))
	for _, c := range comments {
		ids[c.ID] = true
	}
	count := 0
	for _, c := range comments {
		if c.ParentID != threadID && !ids[c.ParentID] {
			count++
		}
	}
	return count
}
