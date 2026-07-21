package model

import "time"

type Post struct {
	ID           string     `json:"id"`
	Subreddit    string     `json:"subreddit"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	Author       string     `json:"author,omitempty"`
	Score        *int       `json:"score"`
	CreatedAt    *time.Time `json:"created_at"`
	Permalink    string     `json:"permalink"`
	CommentCount int        `json:"comment_count"`
}

type Comment struct {
	ID        string     `json:"id"`
	ThreadID  string     `json:"thread_id"`
	ParentID  string     `json:"parent_id"`
	Depth     int        `json:"depth"`
	Author    string     `json:"author,omitempty"`
	Body      string     `json:"body"`
	Score     *int       `json:"score"`
	CreatedAt *time.Time `json:"created_at"`
	Permalink string     `json:"permalink"`
	Order     int        `json:"order"`
}

type Placeholder struct {
	ParentID string `json:"parent_id"`
	Path     string `json:"path"`
	Cursor   string `json:"cursor"`
	Depth    int    `json:"depth"`
	Order    int    `json:"order"`
}

// TraversalItem preserves the upstream tree position shared by comments and
// continuation markers. Exactly one field is populated.
type TraversalItem struct {
	Comment     *Comment
	Placeholder *Placeholder
}

type ParseResult struct {
	Post               Post
	Comments           []Comment
	Placeholders       []Placeholder
	Traversal          []TraversalItem
	DeclaredTotal      int
	DeclaredTotalKnown bool
}

type Completeness struct {
	Complete         bool   `json:"complete"`
	StopReason       string `json:"stop_reason"`
	DeclaredTotal    int    `json:"declared_total"`
	FetchedUnique    int    `json:"fetched_unique"`
	UnresolvedMore   int    `json:"unresolved_more"`
	FailedMore       int    `json:"failed_more"`
	MoreAttempted    int    `json:"more_attempted"`
	MoreSucceeded    int    `json:"more_succeeded"`
	OrphanedComments int    `json:"orphaned_comments"`
}

type Snapshot struct {
	Post           Post         `json:"post"`
	Comments       []Comment    `json:"comments"`
	SourceURL      string       `json:"source_url"`
	Sort           string       `json:"sort"`
	FetchedAt      time.Time    `json:"fetched_at"`
	FocusCommentID string       `json:"focus_comment_id,omitempty"`
	Completeness   Completeness `json:"completeness"`
}

func IsValidStopReason(reason string) bool {
	switch reason {
	case "exhausted", "exhausted_across_sorts", "declared_count_mismatch",
		"max_comments", "max_comments_across_sorts", "max_requests", "max_requests_across_sorts",
		"deadline", "deadline_across_sorts",
		"expansion_transient", "expansion_transient_across_sorts", "transient_failure_across_sorts",
		"expansion_schema", "expansion_schema_across_sorts", "schema_failure_across_sorts",
		"expansion_permanent", "expansion_permanent_across_sorts", "permanent_failure_across_sorts",
		"unsafe_continuation", "unsafe_continuation_across_sorts",
		"orphaned_comments", "orphaned_comments_across_sorts", "partial_across_sorts":
		return true
	default:
		return false
	}
}
