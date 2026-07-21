package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

var (
	threadFullname  = regexp.MustCompile(`^t3_[a-z0-9]+$`)
	commentFullname = regexp.MustCompile(`^t1_[a-z0-9]+$`)
)

type Store struct {
	db     *sql.DB
	path   string
	hasFTS bool
}

type CommentContext struct {
	Post         model.Post      `json:"post"`
	Comment      model.Comment   `json:"comment"`
	Ancestors    []model.Comment `json:"ancestors"`
	Replies      []model.Comment `json:"replies"`
	KnownReplies int             `json:"known_replies"`
}

type SearchResult struct {
	ID        string `json:"id"`
	ParentID  string `json:"parent_id"`
	Depth     int    `json:"depth"`
	Author    string `json:"author,omitempty"`
	Score     *int   `json:"score"`
	Permalink string `json:"permalink"`
	Snippet   string `json:"snippet"`
}

type Stats struct {
	Path          string `json:"path"`
	SchemaVersion int    `json:"schema_version"`
	ThreadCount   int    `json:"thread_count"`
	CommentCount  int    `json:"comment_count"`
	LatestFetchAt string `json:"latest_fetch_at,omitempty"`
	SearchMode    string `json:"search_mode"`
}

func Open(path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve store path: %w", err)
	}
	parent, err := secureStoreParent(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	// Use the checked, symlink-free parent from this point forward. Besides
	// making Path unambiguous, this prevents a parent symlink from being
	// redirected between validation and SQLite opening the database.
	abs = filepath.Join(parent, filepath.Base(abs))
	if err := secureSQLiteFiles(abs, true); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	// modernc.org/sqlite applies every _pragma value when it constructs a
	// connection. database/sql is allowed to discard and replace connections,
	// so configuring only the first connection would not preserve these
	// connection-scoped safety properties for the Store lifetime.
	q := u.Query()
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	pinned, err := pinSQLiteDatabase(abs)
	if err != nil {
		return nil, err
	}
	defer pinned.Close()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	if err := verifyPinnedSQLiteDatabase(pinned, abs); err != nil {
		db.Close()
		return nil, err
	}
	for _, pragma := range []string{"PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL", "PRAGMA busy_timeout=5000"} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure SQLite: %w", err)
		}
	}
	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil || !strings.EqualFold(journalMode, "wal") {
		db.Close()
		if err != nil {
			return nil, fmt.Errorf("configure SQLite journal mode: %w", err)
		}
		return nil, fmt.Errorf("configure SQLite journal mode: SQLite declined WAL mode")
	}
	s := &Store{db: db, path: abs}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := secureSQLiteFiles(abs, false); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func secureStoreParent(parent string) (string, error) {
	if info, err := os.Lstat(parent); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("store directory final parent is a symbolic link")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect store directory: %w", err)
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create store directory: %w", err)
	}
	info, err := os.Lstat(parent)
	if err != nil {
		return "", fmt.Errorf("inspect store directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("store directory final parent is a symbolic link")
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolve store directory: %w", err)
	}
	info, err = os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect store directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("store directory is not a directory")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("store directory is group/world-writable (mode %04o)", info.Mode().Perm())
	}
	if err := rejectMutableAncestors(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func rejectMutableAncestors(parent string) error {
	for ancestor := filepath.Dir(parent); ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil {
			return fmt.Errorf("inspect store directory ancestor: %w", err)
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("store directory has a group/world-writable non-sticky ancestor")
		}
		next := filepath.Dir(ancestor)
		if next == ancestor {
			break
		}
	}
	return nil
}

func pinSQLiteDatabase(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("pin SQLite database: %w", err)
	}
	if err := verifyPinnedSQLiteDatabase(file, path); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func verifyPinnedSQLiteDatabase(file *os.File, path string) error {
	openedInfo, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect pinned SQLite database: %w", err)
	}
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("reinspect SQLite database path: %w", err)
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return fmt.Errorf("SQLite database path is not a regular non-symlink file")
	}
	if !os.SameFile(openedInfo, pathInfo) {
		return fmt.Errorf("SQLite database path changed before SQLite opened it")
	}
	return nil
}

func secureSQLiteFiles(path string, createDatabase bool) error {
	paths := []string{path, path + "-wal", path + "-shm", path + "-journal"}
	type fileState struct {
		name   string
		exists bool
	}
	states := make([]fileState, len(paths))
	// Inspect every path before changing any of them. In particular, a bad
	// sidecar must be rejected before a missing database is pre-created.
	for i, name := range paths {
		info, err := os.Lstat(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect SQLite file %s: %w", name, err)
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("SQLite file %s is a symbolic link", name)
		}
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("SQLite file %s is not a regular file", name)
		}
		states[i] = fileState{name: name, exists: err == nil}
	}

	for i, state := range states {
		name, exists := state.name, state.exists
		if !exists && (i > 0 || !createDatabase) {
			continue
		}

		flags := os.O_RDWR
		if !exists {
			// Pre-create the database with no group or world bits before handing
			// its path to SQLite. A process umask can only remove these bits, so
			// there is no permissive DSN-creation window. O_EXCL also prevents a
			// path inserted after Lstat from being followed.
			flags |= os.O_CREATE | os.O_EXCL
		}
		file, err := os.OpenFile(name, flags, 0o600)
		if errors.Is(err, os.ErrPermission) {
			// The owner can repair an existing mode such as 000 even when it
			// cannot initially open the file for writing.
			if chmodErr := os.Chmod(name, 0o600); chmodErr == nil {
				file, err = os.OpenFile(name, flags, 0o600)
			}
		}
		if err != nil {
			return fmt.Errorf("secure SQLite file %s: %w", name, err)
		}
		openedInfo, statErr := file.Stat()
		if statErr != nil {
			file.Close()
			return fmt.Errorf("inspect SQLite file %s: %w", name, statErr)
		}
		pathInfo, lstatErr := os.Lstat(name)
		if lstatErr != nil {
			file.Close()
			return fmt.Errorf("reinspect SQLite file %s: %w", name, lstatErr)
		}
		if pathInfo.Mode()&os.ModeSymlink != 0 {
			file.Close()
			return fmt.Errorf("SQLite file %s is a symbolic link", name)
		}
		if !os.SameFile(openedInfo, pathInfo) {
			file.Close()
			return fmt.Errorf("SQLite file %s changed while being secured", name)
		}
		if !openedInfo.Mode().IsRegular() {
			file.Close()
			return fmt.Errorf("SQLite file %s is not a regular file", name)
		}
		if err := file.Chmod(0o600); err != nil {
			file.Close()
			return fmt.Errorf("restrict SQLite file %s: %w", name, err)
		}
		if err := file.Close(); err != nil {
			return fmt.Errorf("close SQLite file %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }
func (s *Store) Path() string { return s.path }
func (s *Store) HasFTS() bool { return s.hasFTS }

func (s *Store) migrate() error {
	var schemaVersion int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&schemaVersion); err != nil {
		return fmt.Errorf("read store schema version: %w", err)
	}
	if schemaVersion < 0 || schemaVersion > 1 {
		return fmt.Errorf("unsupported store schema version %d", schemaVersion)
	}
	const base = `
CREATE TABLE IF NOT EXISTS threads (
 id TEXT PRIMARY KEY,
 subreddit TEXT NOT NULL,
 title TEXT NOT NULL,
 body TEXT NOT NULL DEFAULT '',
 author TEXT,
 score INTEGER,
 permalink TEXT NOT NULL,
 created_at TEXT,
 comment_count INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE IF NOT EXISTS comments (
 rowid INTEGER PRIMARY KEY,
 id TEXT NOT NULL UNIQUE,
 thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
 parent_id TEXT NOT NULL,
 depth INTEGER NOT NULL CHECK(depth >= 0),
 body TEXT NOT NULL DEFAULT '',
 author TEXT,
 score INTEGER,
 permalink TEXT NOT NULL,
 created_at TEXT,
 order_index INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS comments_thread_order ON comments(thread_id, order_index, id);
CREATE INDEX IF NOT EXISTS comments_thread_parent ON comments(thread_id, parent_id, order_index, id);
CREATE TABLE IF NOT EXISTS fetch_manifest (
 thread_id TEXT PRIMARY KEY REFERENCES threads(id) ON DELETE CASCADE,
 source_url TEXT NOT NULL,
 sort TEXT NOT NULL,
 fetched_at TEXT NOT NULL,
 focus_comment_id TEXT,
 complete INTEGER NOT NULL CHECK(complete IN (0,1)),
 stop_reason TEXT NOT NULL,
 declared_total INTEGER NOT NULL,
 fetched_unique INTEGER NOT NULL,
 unresolved_more INTEGER NOT NULL,
 failed_more INTEGER NOT NULL,
 more_attempted INTEGER NOT NULL,
 more_succeeded INTEGER NOT NULL,
 orphaned_comments INTEGER NOT NULL
) STRICT;
PRAGMA user_version = 1;`
	if _, err := s.db.Exec(base); err != nil {
		return fmt.Errorf("migrate store: %w", err)
	}
	const dropFTSTriggers = `
DROP TRIGGER IF EXISTS comments_ai;
	DROP TRIGGER IF EXISTS comments_ad;
DROP TRIGGER IF EXISTS comments_au;`
	if _, err := s.db.Exec(dropFTSTriggers); err != nil {
		return fmt.Errorf("reset FTS triggers: %w", err)
	}
	const fts = `
CREATE VIRTUAL TABLE IF NOT EXISTS comment_fts USING fts5(body, author, content='comments', content_rowid='rowid', tokenize='unicode61');
CREATE TRIGGER comments_ai AFTER INSERT ON comments BEGIN
 INSERT INTO comment_fts(rowid, body, author) VALUES (new.rowid, new.body, new.author);
END;
CREATE TRIGGER comments_ad AFTER DELETE ON comments BEGIN
 INSERT INTO comment_fts(comment_fts, rowid, body, author) VALUES ('delete', old.rowid, old.body, old.author);
END;
CREATE TRIGGER comments_au AFTER UPDATE OF body, author ON comments BEGIN
 INSERT INTO comment_fts(comment_fts, rowid, body, author) VALUES ('delete', old.rowid, old.body, old.author);
 INSERT INTO comment_fts(rowid, body, author) VALUES (new.rowid, new.body, new.author);
END;`
	if _, err := s.db.Exec(fts); err != nil {
		if _, dropErr := s.db.Exec(dropFTSTriggers); dropErr != nil {
			return fmt.Errorf("disable unusable FTS triggers: %w", dropErr)
		}
		return nil
	}
	// External-content FTS tables do not automatically index rows that
	// predate table/trigger creation. Rebuild on open so an installation
	// that gains FTS5 support never silently misses existing comments.
	if _, err := s.db.Exec(`INSERT INTO comment_fts(comment_fts) VALUES('rebuild')`); err != nil {
		if _, dropErr := s.db.Exec(dropFTSTriggers); dropErr != nil {
			return fmt.Errorf("disable unbuilt FTS triggers: %w", dropErr)
		}
		return nil
	}
	s.hasFTS = true
	return nil
}

func (s *Store) SaveSnapshot(snap model.Snapshot) error {
	if err := validateSnapshot(snap); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin snapshot transaction: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO threads(id,subreddit,title,body,author,score,permalink,created_at,comment_count)
VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET subreddit=excluded.subreddit,title=excluded.title,body=excluded.body,author=excluded.author,score=excluded.score,permalink=excluded.permalink,created_at=excluded.created_at,comment_count=excluded.comment_count`,
		snap.Post.ID, snap.Post.Subreddit, snap.Post.Title, snap.Post.Body, nullableString(snap.Post.Author), nullableInt(snap.Post.Score), snap.Post.Permalink, nullableTime(snap.Post.CreatedAt), snap.Post.CommentCount)
	if err != nil {
		return fmt.Errorf("save post: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM comments WHERE thread_id=?`, snap.Post.ID); err != nil {
		return fmt.Errorf("replace comments: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO comments(id,thread_id,parent_id,depth,body,author,score,permalink,created_at,order_index) VALUES(?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return fmt.Errorf("prepare comments: %w", err)
	}
	defer stmt.Close()
	for i, c := range snap.Comments {
		if c.ThreadID != snap.Post.ID || !strings.HasPrefix(c.ID, "t1_") {
			return fmt.Errorf("comment %q does not belong to %q", c.ID, snap.Post.ID)
		}
		if _, err := stmt.Exec(c.ID, c.ThreadID, c.ParentID, c.Depth, c.Body, nullableString(c.Author), nullableInt(c.Score), c.Permalink, nullableTime(c.CreatedAt), i); err != nil {
			return fmt.Errorf("save comment %s: %w", c.ID, err)
		}
	}
	m := snap.Completeness
	_, err = tx.Exec(`INSERT INTO fetch_manifest(thread_id,source_url,sort,fetched_at,focus_comment_id,complete,stop_reason,declared_total,fetched_unique,unresolved_more,failed_more,more_attempted,more_succeeded,orphaned_comments)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(thread_id) DO UPDATE SET source_url=excluded.source_url,sort=excluded.sort,fetched_at=excluded.fetched_at,focus_comment_id=excluded.focus_comment_id,complete=excluded.complete,stop_reason=excluded.stop_reason,declared_total=excluded.declared_total,fetched_unique=excluded.fetched_unique,unresolved_more=excluded.unresolved_more,failed_more=excluded.failed_more,more_attempted=excluded.more_attempted,more_succeeded=excluded.more_succeeded,orphaned_comments=excluded.orphaned_comments`,
		snap.Post.ID, snap.SourceURL, snap.Sort, snap.FetchedAt.UTC().Format(time.RFC3339Nano), nullableString(snap.FocusCommentID), boolInt(m.Complete), m.StopReason, m.DeclaredTotal, m.FetchedUnique, m.UnresolvedMore, m.FailedMore, m.MoreAttempted, m.MoreSucceeded, m.OrphanedComments)
	if err != nil {
		return fmt.Errorf("save manifest: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit snapshot: %w", err)
	}
	return nil
}

func validateSnapshot(snap model.Snapshot) error {
	if !threadFullname.MatchString(snap.Post.ID) {
		return fmt.Errorf("invalid post fullname")
	}
	if snap.Post.Subreddit == "" || snap.Post.CommentCount < 0 || snap.SourceURL == "" || snap.Sort == "" || snap.FetchedAt.IsZero() {
		return fmt.Errorf("snapshot metadata is incomplete")
	}
	sourceRef, err := parseStoredRedditPermalink(snap.SourceURL)
	if err != nil || snap.SourceURL != sourceRef.CanonicalURL || sourceRef.ThreadID != snap.Post.ID || !strings.EqualFold(sourceRef.Subreddit, snap.Post.Subreddit) {
		return fmt.Errorf("snapshot source URL identity is invalid")
	}
	if snap.Post.Permalink != "" {
		postRef, err := parseStoredRedditPermalink(snap.Post.Permalink)
		if err != nil || postRef.FocusCommentID != "" || postRef.ThreadID != snap.Post.ID || !strings.EqualFold(postRef.Subreddit, snap.Post.Subreddit) {
			return fmt.Errorf("post permalink identity is invalid")
		}
	}
	if snap.FocusCommentID != "" && !commentFullname.MatchString(snap.FocusCommentID) {
		return fmt.Errorf("invalid focus comment fullname")
	}
	switch snap.Sort {
	case "all", "confidence", "new", "top", "controversial", "old", "qa":
	default:
		return fmt.Errorf("invalid snapshot sort")
	}

	byID := make(map[string]model.Comment, len(snap.Comments))
	for index, comment := range snap.Comments {
		if !commentFullname.MatchString(comment.ID) || comment.ThreadID != snap.Post.ID || comment.Depth < 0 {
			return fmt.Errorf("invalid comment identity")
		}
		if comment.Permalink != "" {
			commentRef, err := parseStoredRedditPermalink(comment.Permalink)
			if err != nil || commentRef.ThreadID != snap.Post.ID || commentRef.FocusCommentID != comment.ID || !strings.EqualFold(commentRef.Subreddit, snap.Post.Subreddit) {
				return fmt.Errorf("comment permalink identity is invalid")
			}
		}
		if comment.ParentID != snap.Post.ID && !commentFullname.MatchString(comment.ParentID) {
			return fmt.Errorf("invalid comment parent identity")
		}
		if comment.ParentID == comment.ID {
			return fmt.Errorf("comment cannot parent itself")
		}
		if _, duplicate := byID[comment.ID]; duplicate {
			return fmt.Errorf("duplicate comment fullname")
		}
		if comment.Order != index {
			return fmt.Errorf("comment order is not canonical")
		}
		byID[comment.ID] = comment
	}

	orphans := 0
	for _, comment := range snap.Comments {
		if comment.ParentID == snap.Post.ID {
			if comment.Depth != 0 {
				return fmt.Errorf("top-level comment has inconsistent depth")
			}
			continue
		}
		parent, found := byID[comment.ParentID]
		if !found {
			orphans++
			continue
		}
		if comment.Depth != parent.Depth+1 {
			return fmt.Errorf("comment hierarchy has inconsistent depth")
		}
	}

	m := snap.Completeness
	if m.DeclaredTotal < 0 || m.FetchedUnique < 0 || m.UnresolvedMore < 0 || m.FailedMore < 0 || m.MoreAttempted < 0 || m.MoreSucceeded < 0 || m.OrphanedComments < 0 {
		return fmt.Errorf("negative completeness counter")
	}
	if m.FetchedUnique != len(snap.Comments) || m.OrphanedComments != orphans || m.DeclaredTotal < snap.Post.CommentCount || m.DeclaredTotal < m.FetchedUnique {
		return fmt.Errorf("completeness counters do not match the snapshot")
	}
	if m.MoreSucceeded > m.MoreAttempted || m.FailedMore > m.MoreAttempted || m.MoreSucceeded+m.FailedMore != m.MoreAttempted || m.FailedMore > m.UnresolvedMore {
		return fmt.Errorf("continuation counters are inconsistent")
	}
	if m.StopReason == "" {
		return fmt.Errorf("snapshot stop reason is empty")
	}
	if !model.IsValidStopReason(m.StopReason) {
		return fmt.Errorf("snapshot stop reason is unrecognized")
	}
	if m.Complete {
		if m.StopReason != "exhausted" && m.StopReason != "exhausted_across_sorts" {
			return fmt.Errorf("complete snapshot has an incomplete stop reason")
		}
		if m.UnresolvedMore != 0 || m.FailedMore != 0 || m.OrphanedComments != 0 || m.FetchedUnique < m.DeclaredTotal {
			return fmt.Errorf("complete snapshot has unresolved completeness conditions")
		}
	}
	if !m.Complete && (m.StopReason == "exhausted" || m.StopReason == "exhausted_across_sorts") {
		return fmt.Errorf("incomplete snapshot has a complete stop reason")
	}
	return nil
}

func parseStoredRedditPermalink(raw string) (redditurl.Reference, error) {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return redditurl.Reference{}, fmt.Errorf("stored Reddit permalink is not canonical")
	}
	return redditurl.Parse(raw)
}

func (s *Store) GetThread(threadID string) (model.Snapshot, error) {
	var snap model.Snapshot
	var score sql.NullInt64
	var created, fetched, focus string
	var complete int
	row := s.db.QueryRow(`SELECT t.id,t.subreddit,t.title,t.body,COALESCE(t.author,''),t.score,t.permalink,COALESCE(t.created_at,''),t.comment_count,m.source_url,m.sort,m.fetched_at,COALESCE(m.focus_comment_id,''),m.complete,m.stop_reason,m.declared_total,m.fetched_unique,m.unresolved_more,m.failed_more,m.more_attempted,m.more_succeeded,m.orphaned_comments FROM threads t JOIN fetch_manifest m ON m.thread_id=t.id WHERE t.id=?`, threadID)
	err := row.Scan(&snap.Post.ID, &snap.Post.Subreddit, &snap.Post.Title, &snap.Post.Body, &snap.Post.Author, &score, &snap.Post.Permalink, &created, &snap.Post.CommentCount, &snap.SourceURL, &snap.Sort, &fetched, &focus, &complete, &snap.Completeness.StopReason, &snap.Completeness.DeclaredTotal, &snap.Completeness.FetchedUnique, &snap.Completeness.UnresolvedMore, &snap.Completeness.FailedMore, &snap.Completeness.MoreAttempted, &snap.Completeness.MoreSucceeded, &snap.Completeness.OrphanedComments)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Snapshot{}, ErrNotFound
	}
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("load thread: %w", err)
	}
	snap.Post.Score = intPtr(score)
	snap.Post.CreatedAt = timePtr(created)
	if parsed, err := time.Parse(time.RFC3339Nano, fetched); err == nil {
		snap.FetchedAt = parsed
	}
	snap.FocusCommentID = focus
	snap.Completeness.Complete = complete == 1
	comments, err := s.listComments(threadID)
	if err != nil {
		return model.Snapshot{}, err
	}
	snap.Comments = comments
	return snap, nil
}

func (s *Store) listComments(threadID string) ([]model.Comment, error) {
	rows, err := s.db.Query(`SELECT id,thread_id,parent_id,depth,body,COALESCE(author,''),score,permalink,COALESCE(created_at,''),order_index FROM comments WHERE thread_id=? ORDER BY order_index,id`, threadID)
	if err != nil {
		return nil, fmt.Errorf("list comments: %w", err)
	}
	defer rows.Close()
	out := make([]model.Comment, 0)
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetCommentContext(commentID string, replyLimit int) (CommentContext, error) {
	var threadID string
	if err := s.db.QueryRow(`SELECT thread_id FROM comments WHERE id=?`, commentID).Scan(&threadID); errors.Is(err, sql.ErrNoRows) {
		return CommentContext{}, ErrNotFound
	} else if err != nil {
		return CommentContext{}, fmt.Errorf("resolve comment: %w", err)
	}
	snap, err := s.GetThread(threadID)
	if err != nil {
		return CommentContext{}, err
	}
	byID := make(map[string]model.Comment, len(snap.Comments))
	children := make(map[string][]model.Comment)
	for _, c := range snap.Comments {
		byID[c.ID] = c
		children[c.ParentID] = append(children[c.ParentID], c)
	}
	target, ok := byID[commentID]
	if !ok {
		return CommentContext{}, ErrNotFound
	}
	ancestors := make([]model.Comment, 0)
	seen := map[string]bool{target.ID: true}
	for parent := target.ParentID; strings.HasPrefix(parent, "t1_") && !seen[parent]; {
		seen[parent] = true
		c, ok := byID[parent]
		if !ok {
			break
		}
		ancestors = append(ancestors, c)
		parent = c.ParentID
	}
	for i, j := 0, len(ancestors)-1; i < j; i, j = i+1, j-1 {
		ancestors[i], ancestors[j] = ancestors[j], ancestors[i]
	}
	replies := children[target.ID]
	if replies == nil {
		replies = make([]model.Comment, 0)
	}
	known := len(replies)
	if replyLimit >= 0 && len(replies) > replyLimit {
		replies = replies[:replyLimit]
	}
	return CommentContext{Post: snap.Post, Comment: target, Ancestors: ancestors, Replies: replies, KnownReplies: known}, nil
}

func (s *Store) SearchComments(threadID, query string, limit int) ([]SearchResult, string, error) {
	exists, err := s.threadExists(threadID)
	if err != nil {
		return nil, "", err
	}
	if !exists {
		return nil, "", ErrNotFound
	}
	if limit < 1 {
		limit = 20
	}
	if s.hasFTS {
		rows, err := s.db.Query(`SELECT c.id,c.parent_id,c.depth,COALESCE(c.author,''),c.score,c.permalink,snippet(comment_fts,0,'[',']','…',20) FROM comment_fts JOIN comments c ON c.rowid=comment_fts.rowid WHERE comment_fts MATCH ? AND c.thread_id=? ORDER BY bm25(comment_fts),c.order_index LIMIT ?`, query, threadID, limit)
		if err == nil {
			out, scanErr := scanSearchRows(rows)
			return out, "fts5", scanErr
		}
	}
	pattern := "%" + escapeLike(query) + "%"
	rows, err := s.db.Query(`SELECT id,parent_id,depth,COALESCE(author,''),score,permalink,body FROM comments WHERE thread_id=? AND (body LIKE ? ESCAPE '\' OR author LIKE ? ESCAPE '\') ORDER BY order_index LIMIT ?`, threadID, pattern, pattern, limit)
	if err != nil {
		return nil, "substring", fmt.Errorf("search comments: %w", err)
	}
	out, err := scanSearchRows(rows)
	return out, "substring", err
}

func (s *Store) threadExists(threadID string) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM threads WHERE id=?)`, threadID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check thread existence: %w", err)
	}
	return exists, nil
}

func (s *Store) Stats() (Stats, error) {
	stats := Stats{Path: s.path, SchemaVersion: 1, SearchMode: "substring"}
	if s.hasFTS {
		stats.SearchMode = "fts5"
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM threads`).Scan(&stats.ThreadCount); err != nil {
		return Stats{}, fmt.Errorf("count threads: %w", err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM comments`).Scan(&stats.CommentCount); err != nil {
		return Stats{}, fmt.Errorf("count comments: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COALESCE(max(fetched_at),'') FROM fetch_manifest`).Scan(&stats.LatestFetchAt); err != nil {
		return Stats{}, fmt.Errorf("read latest fetch: %w", err)
	}
	return stats, nil
}

func (s *Store) QuickCheck() error {
	var result string
	if err := s.db.QueryRow(`PRAGMA quick_check`).Scan(&result); err != nil {
		return fmt.Errorf("SQLite quick_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("SQLite quick_check: %s", result)
	}
	return nil
}

type rowScanner interface{ Scan(...any) error }

func scanComment(row rowScanner) (model.Comment, error) {
	var c model.Comment
	var score sql.NullInt64
	var created string
	if err := row.Scan(&c.ID, &c.ThreadID, &c.ParentID, &c.Depth, &c.Body, &c.Author, &score, &c.Permalink, &created, &c.Order); err != nil {
		return model.Comment{}, fmt.Errorf("scan comment: %w", err)
	}
	c.Score = intPtr(score)
	c.CreatedAt = timePtr(created)
	return c, nil
}

func scanSearchRows(rows *sql.Rows) ([]SearchResult, error) {
	defer rows.Close()
	out := make([]SearchResult, 0)
	for rows.Next() {
		var r SearchResult
		var score sql.NullInt64
		if err := rows.Scan(&r.ID, &r.ParentID, &r.Depth, &r.Author, &score, &r.Permalink, &r.Snippet); err != nil {
			return nil, fmt.Errorf("scan search result: %w", err)
		}
		r.Score = intPtr(score)
		out = append(out, r)
	}
	return out, rows.Err()
}

func nullableInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}
func nullableString(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func nullableTime(v *time.Time) any {
	if v == nil {
		return nil
	}
	return v.UTC().Format(time.RFC3339Nano)
}
func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	x := int(v.Int64)
	return &x
}
func timePtr(v string) *time.Time {
	if v == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return nil
	}
	return &t
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
func escapeLike(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `%`, `\%`)
	return strings.ReplaceAll(v, `_`, `\_`)
}
