package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prrcarvalho/reddit-agent/internal/client"
	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
	"github.com/prrcarvalho/reddit-agent/internal/store"
)

const Version = "0.1.0"

var corpusSorts = []string{"confidence", "new", "top", "controversial", "old", "qa"}

var fullname = regexp.MustCompile(`^t[13]_[a-z0-9]+$`)

type globalOptions struct {
	Store  string
	Pretty bool
}

type outputInfo struct {
	Limit     int  `json:"limit"`
	Returned  int  `json:"returned"`
	Truncated bool `json:"truncated"`
}

type pageInfo struct {
	Offset     int  `json:"offset"`
	Limit      int  `json:"limit"`
	Returned   int  `json:"returned"`
	Total      int  `json:"total"`
	Truncated  bool `json:"truncated"`
	NextOffset *int `json:"next_offset,omitempty"`
}

type threadData struct {
	Origin         string             `json:"origin"`
	SourceURL      string             `json:"source_url"`
	FocusCommentID string             `json:"focus_comment_id,omitempty"`
	Sort           string             `json:"sort"`
	FetchedAt      time.Time          `json:"fetched_at"`
	Post           model.Post         `json:"post"`
	Comments       []model.Comment    `json:"comments"`
	Output         outputInfo         `json:"output"`
	Completeness   model.Completeness `json:"completeness"`
}

type envelope struct {
	Schema string `json:"schema"`
	OK     bool   `json:"ok"`
	Data   any    `json:"data,omitempty"`
	Error  any    `json:"error,omitempty"`
}

type errorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Details   any    `json:"details,omitempty"`
}

func Run(args []string, stdout, stderr io.Writer) int {
	global, args, err := parseGlobal(args)
	if err != nil {
		return writeError(stdout, global.Pretty, 2, "invalid_arguments", err.Error(), false, nil)
	}
	if len(args) == 0 {
		return writeError(stdout, global.Pretty, 2, "missing_command", "run `reddit-agent schema` to discover commands", false, nil)
	}
	if args[0] == "--version" || args[0] == "version" {
		if len(args) != 1 {
			return writeError(stdout, global.Pretty, 2, "invalid_arguments", "version takes no arguments", false, nil)
		}
		return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/version.v1", OK: true, Data: map[string]any{"version": Version}})
	}
	if args[0] == "schema" || args[0] == "commands" {
		return runSchema(args[1:], stdout, global.Pretty)
	}
	if args[0] == "--help" || args[0] == "help" {
		return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/help.v1", OK: true, Data: map[string]any{"usage": "reddit-agent [--store PATH] <command>", "discovery": "reddit-agent schema"}})
	}

	switch args[0] {
	case "thread":
		return runThread(global, args[1:], stdout, stderr)
	case "comment":
		return runComment(global, args[1:], stdout)
	case "comments":
		return runComments(global, args[1:], stdout)
	case "status":
		return runStatus(global, args[1:], stdout)
	case "doctor":
		return runDoctor(global, args[1:], stdout)
	default:
		return writeError(stdout, global.Pretty, 2, "unknown_command", "unknown command; run `reddit-agent schema` for discovery", false, nil)
	}
}

func runThread(global globalOptions, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return writeError(stdout, global.Pretty, 2, "missing_subcommand", "thread requires fetch or show", false, nil)
	}
	switch args[0] {
	case "fetch":
		opts, pos, err := parseOptions(args[1:], map[string]bool{"sort": true, "max-comments": true, "max-requests": true, "timeout": true, "limit": true, "max-bytes": true})
		if err != nil || len(pos) != 1 {
			if err == nil {
				err = fmt.Errorf("usage: thread fetch URL [--sort all|confidence|new|top|controversial|old|qa] [--max-comments 500] [--max-requests 20] [--max-bytes 8388608] [--timeout 45s] [--limit 100]")
			}
			return writeError(stdout, global.Pretty, 2, "invalid_arguments", err.Error(), false, nil)
		}
		ref, err := redditurl.Parse(pos[0])
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_url", "expected an approved Reddit post or comment permalink", false, nil)
		}
		sort := strings.ToLower(option(opts, "sort", "confidence"))
		if !validSort(sort) {
			return writeError(stdout, global.Pretty, 2, "invalid_sort", "sort must be all, confidence, top, new, controversial, old, or qa", false, nil)
		}
		maxComments, err := intOption(opts, "max-comments", 500, 1, 5000)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		maxRequests, err := intOption(opts, "max-requests", 20, 0, 200)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		limit, err := intOption(opts, "limit", 100, 1, 2000)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		maxBytes, err := intOption(opts, "max-bytes", 8<<20, 64<<10, 64<<20)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		timeout, err := time.ParseDuration(option(opts, "timeout", "45s"))
		if err != nil || timeout < time.Second || timeout > 5*time.Minute {
			return writeError(stdout, global.Pretty, 2, "invalid_timeout", "timeout must be between 1s and 5m", false, nil)
		}
		remote := client.New(client.Options{Timeout: timeout, MaxComments: maxComments, MaxRequests: maxRequests, MaxBytes: int64(maxBytes)})
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		snap, err := fetchThread(ctx, remote, ref, sort)
		if err != nil {
			return writeFetchFailure(stdout, global.Pretty, err, ref.ThreadID)
		}
		s, code := openStore(global, stdout)
		if code != 0 {
			return code
		}
		defer s.Close()
		if err := s.SaveSnapshot(snap); err != nil {
			return writeError(stdout, global.Pretty, 6, "store_write_failed", "failed to persist the Reddit snapshot", false, nil)
		}
		if !snap.Completeness.Complete {
			fmt.Fprintf(stderr, "warning: Reddit corpus incomplete (%s; %d fetched, %d unresolved)\n", snap.Completeness.StopReason, snap.Completeness.FetchedUnique, snap.Completeness.UnresolvedMore)
		}
		return writeFetchResult(stdout, global.Pretty, snap, limit)
	case "show", "get":
		opts, pos, err := parseOptions(args[1:], map[string]bool{"limit": true})
		if err != nil || len(pos) != 1 {
			if err == nil {
				err = fmt.Errorf("usage: thread show THREAD_ID_OR_URL [--limit 100]")
			}
			return writeError(stdout, global.Pretty, 2, "invalid_arguments", err.Error(), false, nil)
		}
		threadID, err := normalizeThread(pos[0])
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_thread", err.Error(), false, nil)
		}
		limit, err := intOption(opts, "limit", 100, 1, 2000)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		s, code := openStore(global, stdout)
		if code != 0 {
			return code
		}
		defer s.Close()
		snap, err := s.GetThread(threadID)
		if errors.Is(err, store.ErrNotFound) {
			return writeError(stdout, global.Pretty, 3, "thread_not_found", "thread is not present in the local store", false, map[string]any{"thread_id": threadID})
		}
		if err != nil {
			return writeError(stdout, global.Pretty, 6, "store_read_failed", "failed to read the local store", false, nil)
		}
		return writeThread(stdout, global.Pretty, "store", snap, limit)
	default:
		return writeError(stdout, global.Pretty, 2, "unknown_subcommand", "thread requires fetch or show", false, nil)
	}
}

func runComment(global globalOptions, args []string, stdout io.Writer) int {
	if len(args) == 0 || (args[0] != "show" && args[0] != "get") {
		return writeError(stdout, global.Pretty, 2, "invalid_arguments", "usage: comment show t1_COMMENT_ID [--replies 25]", false, nil)
	}
	opts, pos, err := parseOptions(args[1:], map[string]bool{"replies": true})
	if err != nil || len(pos) != 1 || !strings.HasPrefix(pos[0], "t1_") || !fullname.MatchString(pos[0]) {
		if err == nil {
			err = fmt.Errorf("comment ID must be a canonical t1_ fullname")
		}
		return writeError(stdout, global.Pretty, 2, "invalid_comment", err.Error(), false, nil)
	}
	limit, err := intOption(opts, "replies", 25, 0, 200)
	if err != nil {
		return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
	}
	s, code := openStore(global, stdout)
	if code != 0 {
		return code
	}
	defer s.Close()
	ctx, err := s.GetCommentContext(pos[0], limit)
	if errors.Is(err, store.ErrNotFound) {
		return writeError(stdout, global.Pretty, 3, "comment_not_found", "comment is not present in the local store", false, map[string]any{"comment_id": pos[0]})
	}
	if err != nil {
		return writeError(stdout, global.Pretty, 6, "store_read_failed", "failed to read the local store", false, nil)
	}
	data := map[string]any{
		"post": ctx.Post, "comment": ctx.Comment, "ancestors": ctx.Ancestors, "replies": ctx.Replies,
		"reply_summary": map[string]any{"known": ctx.KnownReplies, "returned": len(ctx.Replies), "limit": limit, "truncated": ctx.KnownReplies > len(ctx.Replies)},
	}
	return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/comment.v1", OK: true, Data: data})
}

func runComments(global globalOptions, args []string, stdout io.Writer) int {
	if len(args) == 0 {
		return writeError(stdout, global.Pretty, 2, "missing_subcommand", "comments requires list or search", false, nil)
	}
	switch args[0] {
	case "list":
		opts, pos, err := parseOptions(args[1:], map[string]bool{"limit": true, "offset": true})
		if err != nil || len(pos) != 1 {
			if err == nil {
				err = fmt.Errorf("usage: comments list THREAD_ID_OR_URL [--offset 0] [--limit 50]")
			}
			return writeError(stdout, global.Pretty, 2, "invalid_arguments", err.Error(), false, nil)
		}
		threadID, err := normalizeThread(pos[0])
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_thread", err.Error(), false, nil)
		}
		limit, err := intOption(opts, "limit", 50, 1, 2000)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		offset, err := intOption(opts, "offset", 0, 0, 10_000_000)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		s, code := openStore(global, stdout)
		if code != 0 {
			return code
		}
		defer s.Close()
		snap, err := s.GetThread(threadID)
		if errors.Is(err, store.ErrNotFound) {
			return writeError(stdout, global.Pretty, 3, "thread_not_found", "thread is not present in the local store", false, map[string]any{"thread_id": threadID})
		}
		if err != nil {
			return writeError(stdout, global.Pretty, 6, "store_read_failed", "failed to read the local store", false, nil)
		}
		start := min(offset, len(snap.Comments))
		end := min(start+limit, len(snap.Comments))
		comments := snap.Comments[start:end]
		page := pageInfo{Offset: offset, Limit: limit, Returned: len(comments), Total: len(snap.Comments), Truncated: end < len(snap.Comments)}
		if page.Truncated {
			next := end
			page.NextOffset = &next
		}
		data := map[string]any{"thread_id": threadID, "comments": comments, "output": page, "completeness": snap.Completeness}
		return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/comments.v1", OK: true, Data: data})
	case "search":
		opts, pos, err := parseOptions(args[1:], map[string]bool{"limit": true})
		if err != nil || len(pos) < 2 {
			if err == nil {
				err = fmt.Errorf("usage: comments search THREAD_ID_OR_URL QUERY [--limit 20]")
			}
			return writeError(stdout, global.Pretty, 2, "invalid_arguments", err.Error(), false, nil)
		}
		threadID, err := normalizeThread(pos[0])
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_thread", err.Error(), false, nil)
		}
		limit, err := intOption(opts, "limit", 20, 1, 200)
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_bound", err.Error(), false, nil)
		}
		query := strings.Join(pos[1:], " ")
		if strings.TrimSpace(query) == "" || len(query) > 4096 || !utf8.ValidString(query) {
			return writeError(stdout, global.Pretty, 2, "invalid_query", "search query must contain text and be at most 4096 UTF-8 bytes", false, nil)
		}
		s, code := openStore(global, stdout)
		if code != 0 {
			return code
		}
		defer s.Close()
		results, mode, err := s.SearchComments(threadID, query, limit)
		if errors.Is(err, store.ErrNotFound) {
			return writeError(stdout, global.Pretty, 3, "thread_not_found", "thread is not present in the local store", false, map[string]any{"thread_id": threadID})
		}
		if err != nil {
			return writeError(stdout, global.Pretty, 6, "search_failed", "failed to search the local comment corpus", false, nil)
		}
		if results == nil {
			results = make([]store.SearchResult, 0)
		}
		return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/search.v1", OK: true, Data: map[string]any{"thread_id": threadID, "query": query, "mode": mode, "results": results, "returned": len(results)}})
	default:
		return writeError(stdout, global.Pretty, 2, "unknown_subcommand", "comments requires list or search", false, nil)
	}
}

func runStatus(global globalOptions, args []string, stdout io.Writer) int {
	if len(args) > 1 {
		return writeError(stdout, global.Pretty, 2, "invalid_arguments", "usage: status [THREAD_ID_OR_URL]", false, nil)
	}
	s, code := openStore(global, stdout)
	if code != 0 {
		return code
	}
	defer s.Close()
	stats, err := s.Stats()
	if err != nil {
		return writeError(stdout, global.Pretty, 6, "store_read_failed", "failed to read the local store", false, nil)
	}
	data := map[string]any{"store": stats}
	if len(args) == 1 {
		threadID, err := normalizeThread(args[0])
		if err != nil {
			return writeError(stdout, global.Pretty, 2, "invalid_thread", err.Error(), false, nil)
		}
		snap, err := s.GetThread(threadID)
		if errors.Is(err, store.ErrNotFound) {
			return writeError(stdout, global.Pretty, 3, "thread_not_found", "thread is not present in the local store", false, map[string]any{"thread_id": threadID})
		}
		if err != nil {
			return writeError(stdout, global.Pretty, 6, "store_read_failed", "failed to read the local store", false, nil)
		}
		data["thread"] = map[string]any{"id": threadID, "title": snap.Post.Title, "fetched_at": snap.FetchedAt, "sort": snap.Sort, "completeness": snap.Completeness}
	}
	return writeEnvelope(stdout, global.Pretty, 0, envelope{Schema: "reddit-agent/status.v1", OK: true, Data: data})
}

func runDoctor(global globalOptions, args []string, stdout io.Writer) int {
	if len(args) != 0 {
		return writeError(stdout, global.Pretty, 2, "invalid_arguments", "doctor takes no arguments", false, nil)
	}
	s, code := openStore(global, stdout)
	if code != 0 {
		return code
	}
	defer s.Close()
	checks := []map[string]any{{"name": "go_runtime", "ok": true, "value": runtime.Version()}, {"name": "store_open", "ok": true, "path": s.Path()}, {"name": "fts5", "ok": s.HasFTS(), "severity": "warning"}}
	quickErr := s.QuickCheck()
	if quickErr != nil {
		checks = append(checks, map[string]any{"name": "sqlite_quick_check", "ok": false})
	} else {
		checks = append(checks, map[string]any{"name": "sqlite_quick_check", "ok": true})
	}
	return writeDoctorResult(stdout, global.Pretty, checks, quickErr)
}

func runSchema(args []string, stdout io.Writer, pretty bool) int {
	commands := []map[string]any{
		{
			"name":        "thread.fetch",
			"usage":       "thread fetch URL [--sort all|confidence|new|top|controversial|old|qa] [--max-comments 500] [--max-requests 20] [--max-bytes 8388608] [--timeout 45s] [--limit 100]",
			"description": "Fetch, recursively expand, normalize, deduplicate, and persist a Reddit thread; use --sort all for a cross-sort corpus",
			"network":     true,
			"bounds": map[string]string{
				"max_comments": "durable unique-comment corpus across all requested sorts; each sort consumes a depth-first tree prefix with replies counted inline",
				"max_requests": "expansion requests shared across all requested sorts: continuation POSTs, then focused-comment recovery GETs",
				"max_bytes":    "decoded bytes per upstream HTTP response",
				"timeout":      "single deadline for the complete network retrieval",
				"limit":        "comment objects returned in the immediate JSON envelope; post and completeness metadata are always returned",
			},
			"limits": map[string]any{
				"max_comments": map[string]any{"type": "integer", "default": 500, "minimum": 1, "maximum": 5000, "unit": "durable unique comments"},
				"max_requests": map[string]any{"type": "integer", "default": 20, "minimum": 0, "maximum": 200, "unit": "expansion requests", "includes": []string{"continuation POSTs", "focused-comment recovery GETs"}, "excludes": []string{"one baseline post-page GET and one comment-tree GET per requested sort", "up to one verification-challenge GET per requested sort", "same-origin GET redirects (at most 10 per GET)"}},
				"max_bytes":    map[string]any{"type": "integer", "default": 8388608, "minimum": 65536, "maximum": 67108864, "unit": "decoded bytes per response"},
				"timeout":      map[string]any{"type": "duration", "default": "45s", "minimum": "1s", "maximum": "5m", "scope": "all network retrieval across requested sorts; SQLite persistence follows under its busy timeout"},
				"limit":        map[string]any{"type": "integer", "default": 100, "minimum": 1, "maximum": 2000, "unit": "immediate comment objects"},
			},
			"completeness": map[string]any{
				"required_fields": []string{"complete", "stop_reason", "declared_total", "fetched_unique", "unresolved_more", "failed_more", "more_attempted", "more_succeeded", "orphaned_comments"},
				"stop_reasons":    fetchStopReasonSchema(),
			},
			"partial_failure": map[string]any{"exit_code": 5, "schema": "reddit-agent/thread.v1", "ok": false, "data": "partial thread snapshot", "error_code": "partial_fetch"},
		},
		{"name": "thread.show", "usage": "thread show THREAD_ID_OR_URL [--limit 100]", "description": "Read the latest stored thread snapshot", "network": false, "bounds": map[string]string{"limit": "immediate comment objects, from 1 through 2000; post and completeness metadata are always returned"}},
		{"name": "comments.list", "usage": "comments list THREAD_ID_OR_URL [--offset 0] [--limit 50]", "description": "Page through stored full comments with stable IDs and parent links", "network": false, "bounds": map[string]string{"offset": "zero-based stored-corpus offset, from 0 through 10000000", "limit": "comment objects returned, from 1 through 2000"}},
		{"name": "comments.search", "usage": "comments search THREAD_ID_OR_URL QUERY [--limit 20]", "description": "Search the stored thread using FTS5 with substring fallback", "network": false, "bounds": map[string]string{"query": "non-empty, at most 4096 UTF-8 bytes", "limit": "search results returned, from 1 through 200"}},
		{"name": "comment.show", "usage": "comment show t1_COMMENT_ID [--replies 25]", "description": "Return one comment with ancestors and direct replies", "network": false, "bounds": map[string]string{"replies": "direct replies returned, from 0 through 200; ancestors are bounded by the stored corpus"}},
		{"name": "status", "usage": "status [THREAD_ID_OR_URL]", "description": "Inspect store and corpus completeness", "network": false},
		{"name": "doctor", "usage": "doctor", "description": "Check runtime and store integrity", "network": false},
		{"name": "schema", "usage": "schema [COMMAND]", "description": "Discover commands and output contracts", "network": false},
		{"name": "version", "usage": "version", "description": "Return the CLI version as JSON", "network": false},
	}
	if len(args) > 1 {
		return writeError(stdout, pretty, 2, "invalid_arguments", "usage: schema [COMMAND]", false, nil)
	}
	data := map[string]any{
		"binary": "reddit-agent", "version": Version, "read_only_remote": true,
		"stdout": "one JSON object", "stderr": "warnings and diagnostics", "commands": commands,
		"exit_codes": map[string]any{"0": "bounded command fulfilled", "2": "invalid arguments", "3": "not found", "4": "network failure", "5": "partial operational failure", "6": "store failure", "7": "upstream schema drift", "70": "internal error"},
	}
	if len(args) == 1 {
		for _, command := range commands {
			if command["name"] == args[0] {
				data = map[string]any{"command": command, "global_flags": map[string]any{"store": map[string]any{"type": "path", "env": "REDDIT_AGENT_STORE"}, "pretty": map[string]any{"type": "boolean", "default": false}}}
				return writeEnvelope(stdout, pretty, 0, envelope{Schema: "reddit-agent/schema.v1", OK: true, Data: data})
			}
		}
		return writeError(stdout, pretty, 3, "command_not_found", "requested command schema was not found", false, nil)
	}
	return writeEnvelope(stdout, pretty, 0, envelope{Schema: "reddit-agent/schema.v1", OK: true, Data: data})
}

func parseGlobal(args []string) (globalOptions, []string, error) {
	global := globalOptions{Store: defaultStorePath()}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--pretty":
			global.Pretty = true
		case args[i] == "--json":
			// JSON is the default; accept the flag so agents do not fail on a safe guess.
		case args[i] == "--store":
			if i+1 >= len(args) {
				return global, nil, fmt.Errorf("--store requires a path")
			}
			i++
			global.Store = args[i]
		case strings.HasPrefix(args[i], "--store="):
			global.Store = strings.TrimPrefix(args[i], "--store=")
		default:
			out = append(out, args[i])
		}
	}
	return global, out, nil
}

func parseOptions(args []string, spec map[string]bool) (map[string]string, []string, error) {
	opts := make(map[string]string)
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			pos = append(pos, arg)
			continue
		}
		nameValue := strings.TrimPrefix(arg, "--")
		name, value, hasValue := strings.Cut(nameValue, "=")
		takesValue, ok := spec[name]
		if !ok {
			return nil, nil, fmt.Errorf("unknown command flag")
		}
		if takesValue && !hasValue {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return nil, nil, fmt.Errorf("--%s requires a value", name)
			}
			i++
			value = args[i]
		}
		if !takesValue {
			value = "true"
		}
		opts[name] = value
	}
	return opts, pos, nil
}

func option(opts map[string]string, name, fallback string) string {
	if value, ok := opts[name]; ok {
		return value
	}
	return fallback
}

func intOption(opts map[string]string, name string, fallback, min, max int) (int, error) {
	raw := option(opts, name, strconv.Itoa(fallback))
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("--%s must be an integer between %d and %d", name, min, max)
	}
	return value, nil
}

func validSort(value string) bool {
	switch strings.ToLower(value) {
	case "all", "confidence", "top", "new", "controversial", "old", "qa":
		return true
	default:
		return false
	}
}

type threadFetcher interface {
	Fetch(context.Context, redditurl.Reference, string) (model.Snapshot, error)
	FetchAll(context.Context, redditurl.Reference, []string) (model.Snapshot, error)
}

func fetchThread(ctx context.Context, remote threadFetcher, ref redditurl.Reference, sort string) (model.Snapshot, error) {
	sort = strings.ToLower(sort)
	if sort == "all" {
		return remote.FetchAll(ctx, ref, corpusSorts)
	}
	return remote.Fetch(ctx, ref, sort)
}

func normalizeThread(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(value, "t3_") && fullname.MatchString(value) {
		return value, nil
	}
	ref, err := redditurl.Parse(value)
	if err != nil {
		return "", fmt.Errorf("expected a canonical t3_ ID or Reddit permalink")
	}
	return ref.ThreadID, nil
}

func openStore(global globalOptions, stdout io.Writer) (*store.Store, int) {
	s, err := store.Open(global.Store)
	if err != nil {
		return nil, writeError(stdout, global.Pretty, 6, "store_unavailable", "local store is unavailable", false, nil)
	}
	return s, 0
}

func writeThread(w io.Writer, pretty bool, origin string, snap model.Snapshot, limit int) int {
	return writeEnvelope(w, pretty, 0, envelope{Schema: "reddit-agent/thread.v1", OK: true, Data: makeThreadData(origin, snap, limit)})
}

func writeFetchResult(w io.Writer, pretty bool, snap model.Snapshot, limit int) int {
	if !isOperationallyPartial(snap.Completeness.StopReason) {
		return writeThread(w, pretty, "network", snap, limit)
	}
	err := errorBody{
		Code:      "partial_fetch",
		Message:   "Reddit thread fetch completed with a partial operational failure",
		Retryable: isPartialRetryable(snap.Completeness.StopReason),
		Details:   map[string]any{"stop_reason": snap.Completeness.StopReason},
	}
	return writeEnvelope(w, pretty, 5, envelope{Schema: "reddit-agent/thread.v1", OK: false, Data: makeThreadData("network", snap, limit), Error: err})
}

func makeThreadData(origin string, snap model.Snapshot, limit int) threadData {
	comments := truncateComments(snap.Comments, limit)
	return threadData{
		Origin: origin, SourceURL: snap.SourceURL, FocusCommentID: snap.FocusCommentID, Sort: snap.Sort, FetchedAt: snap.FetchedAt,
		Post: snap.Post, Comments: comments, Output: outputInfo{Limit: limit, Returned: len(comments), Truncated: len(snap.Comments) > len(comments)}, Completeness: snap.Completeness,
	}
}

func isOperationallyPartial(stopReason string) bool {
	switch stopReason {
	case "expansion_transient", "expansion_transient_across_sorts", "transient_failure_across_sorts",
		"expansion_schema", "expansion_schema_across_sorts", "schema_failure_across_sorts",
		"expansion_permanent", "expansion_permanent_across_sorts", "permanent_failure_across_sorts",
		"deadline", "deadline_across_sorts",
		"unsafe_continuation", "unsafe_continuation_across_sorts",
		"orphaned_comments", "orphaned_comments_across_sorts",
		"partial_across_sorts":
		return true
	default:
		return false
	}
}

func isPartialRetryable(stopReason string) bool {
	switch stopReason {
	case "expansion_transient", "expansion_transient_across_sorts", "transient_failure_across_sorts",
		"deadline", "deadline_across_sorts", "partial_across_sorts":
		return true
	default:
		return false
	}
}

func fetchStopReasonSchema() []map[string]any {
	return []map[string]any{
		{"name": "exhausted", "complete": true, "exit_code": 0, "retryable": false, "meaning": "one sort was fully traversed and accounted"},
		{"name": "exhausted_across_sorts", "complete": true, "exit_code": 0, "retryable": false, "meaning": "every requested sort was traversed and the union was accounted"},
		{"name": "declared_count_mismatch", "complete": false, "exit_code": 0, "retryable": false, "meaning": "traversal exhausted but fewer unique comments were exposed than Reddit declared"},
		{"name": "max_comments", "complete": false, "exit_code": 0, "retryable": false, "meaning": "single-sort durable object limit reached"},
		{"name": "max_comments_across_sorts", "complete": false, "exit_code": 0, "retryable": false, "meaning": "cross-sort durable object limit reached"},
		{"name": "max_requests", "complete": false, "exit_code": 0, "retryable": false, "meaning": "single-command expansion-request limit reached"},
		{"name": "max_requests_across_sorts", "complete": false, "exit_code": 0, "retryable": false, "meaning": "shared cross-sort expansion-request limit reached"},
		{"name": "deadline", "complete": false, "exit_code": 5, "retryable": true, "meaning": "network deadline reached during one sort"},
		{"name": "deadline_across_sorts", "complete": false, "exit_code": 5, "retryable": true, "meaning": "network deadline interrupted a cross-sort fetch"},
		{"name": "expansion_transient", "complete": false, "exit_code": 5, "retryable": true, "meaning": "a continuation failed transiently"},
		{"name": "expansion_transient_across_sorts", "complete": false, "exit_code": 5, "retryable": true, "meaning": "a constituent sort had a transient continuation failure"},
		{"name": "transient_failure_across_sorts", "complete": false, "exit_code": 5, "retryable": true, "meaning": "a later sort failed transiently after trusted earlier data"},
		{"name": "expansion_schema", "complete": false, "exit_code": 5, "retryable": false, "meaning": "continuation markup or identities failed strict validation"},
		{"name": "expansion_schema_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a constituent sort had a continuation schema failure"},
		{"name": "schema_failure_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a later sort failed schema validation after trusted earlier data"},
		{"name": "expansion_permanent", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a continuation failed permanently"},
		{"name": "expansion_permanent_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a constituent sort had a permanent continuation failure"},
		{"name": "permanent_failure_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a later sort failed permanently after trusted earlier data"},
		{"name": "unsafe_continuation", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a continuation route, identity, sort, or redirect was unsafe"},
		{"name": "unsafe_continuation_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "a constituent sort exposed an unsafe continuation"},
		{"name": "orphaned_comments", "complete": false, "exit_code": 5, "retryable": false, "meaning": "one sort left comments without recovered parents"},
		{"name": "orphaned_comments_across_sorts", "complete": false, "exit_code": 5, "retryable": false, "meaning": "the cross-sort union left comments without recovered parents"},
		{"name": "partial_across_sorts", "complete": false, "exit_code": 5, "retryable": true, "meaning": "at least one sort ended operationally incomplete"},
	}
}

func truncateComments(comments []model.Comment, limit int) []model.Comment {
	if len(comments) == 0 {
		return []model.Comment{}
	}
	if len(comments) <= limit {
		return comments
	}
	return comments[:limit]
}

func writeFetchFailure(w io.Writer, pretty bool, err error, threadID string) int {
	details := map[string]any{"thread_id": threadID}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return writeError(w, pretty, 4, "deadline_exceeded", "Reddit fetch deadline exceeded", true, details)
	case client.IsSchemaError(err):
		return writeError(w, pretty, 7, "upstream_schema_drift", "Reddit response did not match the expected Shreddit schema", false, details)
	default:
		return writeError(w, pretty, 4, "fetch_failed", "Reddit fetch failed", client.IsRetryable(err), details)
	}
}

func writeDoctorResult(w io.Writer, pretty bool, checks []map[string]any, failure error) int {
	data := map[string]any{"checks": checks}
	if failure != nil {
		return writeEnvelope(w, pretty, 6, envelope{
			Schema: "reddit-agent/doctor.v1",
			OK:     false,
			Data:   data,
			Error:  errorBody{Code: "doctor_failed", Message: "SQLite integrity check failed", Retryable: false},
		})
	}
	return writeEnvelope(w, pretty, 0, envelope{Schema: "reddit-agent/doctor.v1", OK: true, Data: data})
}

func writeError(w io.Writer, pretty bool, exit int, code, message string, retryable bool, details any) int {
	return writeEnvelope(w, pretty, exit, envelope{Schema: "reddit-agent/error.v1", OK: false, Error: errorBody{Code: code, Message: message, Retryable: retryable, Details: details}})
}

func writeEnvelope(w io.Writer, pretty bool, exit int, value envelope) int {
	if err := writeJSON(w, pretty, value); err != nil {
		return 70
	}
	return exit
}

func writeJSON(w io.Writer, pretty bool, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if pretty {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(value)
}

func defaultStorePath() string {
	if value := os.Getenv("REDDIT_AGENT_STORE"); value != "" {
		return value
	}
	if value := os.Getenv("XDG_DATA_HOME"); value != "" {
		return filepath.Join(value, "reddit-agent", "state.db")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "reddit-agent.db"
	}
	return filepath.Join(home, ".local", "share", "reddit-agent", "state.db")
}
