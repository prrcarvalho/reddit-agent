package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prrcarvalho/reddit-agent/internal/model"
)

func TestSaveAndLoadSnapshotAtomically(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	snap := testSnapshot()
	if err := s.SaveSnapshot(snap); err != nil {
		t.Fatalf("SaveSnapshot() error = %v", err)
	}

	got, err := s.GetThread("t3_abc123")
	if err != nil {
		t.Fatalf("GetThread() error = %v", err)
	}
	if got.Post.Title != snap.Post.Title || len(got.Comments) != 3 {
		t.Fatalf("GetThread() = %#v", got)
	}
	if got.Comments[2].ParentID != "t1_child" {
		t.Fatalf("deep parent = %q", got.Comments[2].ParentID)
	}
}

func TestSaveSnapshotRejectsInconsistentCompletenessAndPreservesPreviousSnapshot(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	original := testSnapshot()
	if err := s.SaveSnapshot(original); err != nil {
		t.Fatal(err)
	}

	invalid := testSnapshot()
	invalid.Post.Title = "must not replace the trusted snapshot"
	invalid.Completeness.UnresolvedMore = 1
	if err := s.SaveSnapshot(invalid); err == nil {
		t.Fatal("SaveSnapshot accepted complete data with an unresolved continuation")
	}

	loaded, err := s.GetThread(original.Post.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Post.Title != original.Post.Title || len(loaded.Comments) != len(original.Comments) {
		t.Fatalf("invalid replacement changed durable snapshot: %#v", loaded)
	}
}

func TestSaveSnapshotRejectsConflictingHierarchyAndCounters(t *testing.T) {
	t.Parallel()
	for _, mutate := range []func(*model.Snapshot){
		func(s *model.Snapshot) { s.Completeness.FetchedUnique++ },
		func(s *model.Snapshot) { s.Completeness.OrphanedComments++ },
		func(s *model.Snapshot) { s.Completeness.FailedMore = 1 },
		func(s *model.Snapshot) { s.Comments[1].ParentID = "t1_missing" },
		func(s *model.Snapshot) { s.Comments[1].Depth = 7 },
		func(s *model.Snapshot) { s.Comments[1].ID = "t1_BAD" },
		func(s *model.Snapshot) { s.SourceURL = "https://example.com/secret" },
		func(s *model.Snapshot) { s.SourceURL += "?access_token=secret" },
		func(s *model.Snapshot) {
			s.Post.Permalink = "https://www.reddit.com/r/golang/comments/abc123/agent_cli/parent/"
		},
		func(s *model.Snapshot) { s.Post.Permalink += "?access_token=secret" },
		func(s *model.Snapshot) {
			s.Comments[1].Permalink = "https://www.reddit.com/r/golang/comments/abc123/agent_cli/other/"
		},
		func(s *model.Snapshot) { s.Comments[1].Permalink += "#secret" },
		func(s *model.Snapshot) { s.Comments[1].Order = 0 },
		func(s *model.Snapshot) { s.Completeness.DeclaredTotal = 2 },
		func(s *model.Snapshot) { s.Completeness.StopReason = "unrecognized" },
		func(s *model.Snapshot) { s.Completeness.MoreAttempted = 1 },
		func(s *model.Snapshot) {
			s.Completeness.MoreAttempted = 2
			s.Completeness.FailedMore = 2
			s.Completeness.UnresolvedMore = 1
		},
		func(s *model.Snapshot) {
			s.Completeness.Complete = false
			s.Completeness.StopReason = "exhausted"
		},
	} {
		s := openTestStore(t)
		snap := testSnapshot()
		mutate(&snap)
		if err := s.SaveSnapshot(snap); err == nil {
			t.Fatalf("SaveSnapshot accepted inconsistent snapshot: %#v", snap)
		}
	}
}

func TestOpenAppliesAndVerifiesSQLiteSafetyPragmas(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	var journal string
	var foreignKeys, synchronous, busyTimeout int
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journal, "wal") || foreignKeys != 1 || synchronous != 2 || busyTimeout != 5000 {
		t.Fatalf("journal=%q foreign_keys=%d synchronous=%d busy_timeout=%d", journal, foreignKeys, synchronous, busyTimeout)
	}
}

func TestSQLiteSafetyPragmasSurviveConnectionReplacement(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)

	// Force every released connection closed. Each QueryRow below therefore
	// runs on a newly constructed driver connection rather than the one Open
	// configured explicitly.
	s.db.SetMaxIdleConns(0)
	if err := s.db.Ping(); err != nil {
		t.Fatal(err)
	}
	var foreignKeys, synchronous, busyTimeout int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA synchronous`).Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 || synchronous != 2 || busyTimeout != 5000 {
		t.Fatalf("replacement connection: foreign_keys=%d synchronous=%d busy_timeout=%d", foreignKeys, synchronous, busyTimeout)
	}
}

func TestCommentContextReturnsAncestorsAndDirectReplies(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	if err := s.SaveSnapshot(testSnapshot()); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCommentContext("t1_child", 10)
	if err != nil {
		t.Fatalf("GetCommentContext() error = %v", err)
	}
	if len(got.Ancestors) != 1 || got.Ancestors[0].ID != "t1_parent" {
		t.Fatalf("Ancestors = %#v", got.Ancestors)
	}
	if len(got.Replies) != 1 || got.Replies[0].ID != "t1_deep" {
		t.Fatalf("Replies = %#v", got.Replies)
	}
}

func TestSearchCommentsReturnsStableIDsAndSnippets(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	if err := s.SaveSnapshot(testSnapshot()); err != nil {
		t.Fatal(err)
	}
	got, mode, err := s.SearchComments("t3_abc123", "contrarian", 5)
	if err != nil {
		t.Fatalf("SearchComments() error = %v", err)
	}
	if mode != "fts5" && mode != "substring" {
		t.Fatalf("mode = %q", mode)
	}
	if len(got) != 1 || got[0].ID != "t1_deep" || got[0].Snippet == "" {
		t.Fatalf("SearchComments() = %#v", got)
	}
}

func TestOpenRebuildsFTSForCommentsStoredBeforeIndexCreation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !first.HasFTS() {
		first.Close()
		t.Skip("SQLite build does not provide FTS5")
	}
	if _, err := first.db.Exec(`DROP TRIGGER comments_ai; DROP TRIGGER comments_ad; DROP TRIGGER comments_au; DROP TABLE comment_fts;`); err != nil {
		first.Close()
		t.Fatalf("remove FTS objects: %v", err)
	}
	first.hasFTS = false
	if err := first.SaveSnapshot(testSnapshot()); err != nil {
		first.Close()
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if !second.HasFTS() {
		t.Fatal("FTS5 was not recreated")
	}
	got, mode, err := second.SearchComments("t3_abc123", "contrarian", 5)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "fts5" || len(got) != 1 || got[0].ID != "t1_deep" {
		t.Fatalf("SearchComments() = %#v, mode=%q; want rebuilt FTS result", got, mode)
	}
}

func TestOpenRepairsStaleFTSTriggersBeforeEnablingFTS(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !first.HasFTS() {
		first.Close()
		t.Skip("SQLite build does not provide FTS5")
	}
	if _, err := first.db.Exec(`DROP TRIGGER comments_ai; CREATE TRIGGER comments_ai AFTER INSERT ON comments BEGIN SELECT 1; END;`); err != nil {
		first.Close()
		t.Fatalf("install stale trigger: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if !second.HasFTS() {
		t.Fatal("FTS5 was not enabled after trigger repair")
	}
	snap := testSnapshot()
	snap.Comments[0].Body = "fresh-trigger-needle"
	if err := second.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	got, mode, err := second.SearchComments(snap.Post.ID, "fresh", 5)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "fts5" || len(got) != 1 || got[0].ID != snap.Comments[0].ID {
		t.Fatalf("SearchComments()=%#v mode=%q, want freshly indexed comment", got, mode)
	}
}

func TestOpenFallsBackCleanlyWhenFTSObjectsAreIncompatible(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE comment_fts(dummy TEXT);`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.HasFTS() {
		t.Fatal("incompatible FTS objects were incorrectly marked usable")
	}
	if err := s.SaveSnapshot(testSnapshot()); err != nil {
		t.Fatalf("substring fallback could not save a snapshot: %v", err)
	}
	got, mode, err := s.SearchComments("t3_abc123", "contrarian", 5)
	if err != nil {
		t.Fatal(err)
	}
	if mode != "substring" || len(got) != 1 || got[0].ID != "t1_deep" {
		t.Fatalf("SearchComments()=%#v mode=%q, want substring fallback", got, mode)
	}
}

func TestOpenRejectsNewerSchemaWithoutDowngradingIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version=2`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if s != nil {
		_ = s.Close()
		t.Fatal("Open() returned a store for a newer schema")
	}
	if err == nil || !strings.Contains(err.Error(), "unsupported store schema version") {
		t.Fatalf("Open() error=%v, want unsupported-version failure", err)
	}

	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var version int
	if err := check.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("user_version=%d, want newer schema left at 2", version)
	}
}

func TestPinnedSQLiteDatabaseDetectsPathReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinned, err := pinSQLiteDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyPinnedSQLiteDatabase(pinned, path); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("verifyPinnedSQLiteDatabase() error = %v, want replacement detection", err)
	}
}

func TestOpenRestrictsDatabaseAndSidecarPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")

	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open() error = %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	if err := first.SaveSnapshot(testSnapshot()); err != nil {
		t.Fatal(err)
	}

	files := []string{path, path + "-wal", path + "-shm"}
	for _, name := range files {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("expected SQLite file %s: %v", filepath.Base(name), err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("new %s permissions = %04o, want 0600", filepath.Base(name), got)
		}
		if err := os.Chmod(name, 0o666); err != nil {
			t.Fatalf("make %s permissive: %v", filepath.Base(name), err)
		}
	}

	second, err := Open(path)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	for _, name := range files {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("stat %s: %v", filepath.Base(name), err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s permissions = %04o, want 0600", filepath.Base(name), got)
		}
	}
	if info, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("existing parent permissions = %04o, want unchanged 0755", got)
	}
}

func TestOpenRejectsSymlinkDatabase(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.db")
	const contents = "do not open as SQLite"
	if err := os.WriteFile(target, []byte(contents), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.db")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if s != nil {
		_ = s.Close()
		t.Fatal("Open() returned a store for a symlink database")
	}
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Open() error = %v, want symbolic link rejection", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != contents {
		t.Fatalf("symlink target contents = %q, want unchanged", got)
	}
	if info, statErr := os.Stat(target); statErr != nil {
		t.Fatal(statErr)
	} else if gotMode := info.Mode().Perm(); gotMode != 0o640 {
		t.Fatalf("symlink target permissions = %04o, want unchanged 0640", gotMode)
	}
}

func TestOpenRejectsSymlinkSidecars(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		suffix := suffix
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, []byte("unchanged"), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0o640); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "state.db")
			if err := os.Symlink(target, path+suffix); err != nil {
				t.Fatal(err)
			}

			s, err := Open(path)
			if s != nil {
				_ = s.Close()
				t.Fatalf("Open() returned a store with symlink sidecar %s", suffix)
			}
			if err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Fatalf("Open() error = %v, want symbolic link rejection", err)
			}
			if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("database created before rejecting sidecar: %v", statErr)
			}
			if info, statErr := os.Stat(target); statErr != nil {
				t.Fatal(statErr)
			} else if gotMode := info.Mode().Perm(); gotMode != 0o640 {
				t.Fatalf("symlink target permissions = %04o, want unchanged 0640", gotMode)
			}
		})
	}
}

func TestOpenRejectsGroupOrWorldWritableParent(t *testing.T) {
	for _, mode := range []os.FileMode{0o720, 0o702} {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "state.db")

			s, err := Open(path)
			if s != nil {
				_ = s.Close()
				t.Fatalf("Open() returned a store in parent mode %04o", mode)
			}
			if err == nil || !strings.Contains(err.Error(), "group/world-writable") {
				t.Fatalf("Open() error = %v, want insecure parent rejection", err)
			}
			if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("database created before rejecting parent: %v", statErr)
			}
		})
	}
}

func TestOpenRejectsFinalParentSymlink(t *testing.T) {
	root := t.TempDir()
	realParent := filepath.Join(root, "real")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedParent := filepath.Join(root, "linked")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}

	s, err := Open(filepath.Join(linkedParent, "state.db"))
	if s != nil {
		_ = s.Close()
		t.Fatal("Open() returned a store through a final-parent symlink")
	}
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Open() error = %v, want parent symlink rejection", err)
	}
}

func TestOpenRejectsSymlinkBeforeFollowingInsecureParent(t *testing.T) {
	root := t.TempDir()
	realParent := filepath.Join(root, "insecure")
	if err := os.Mkdir(realParent, 0o777); err != nil {
		t.Fatal(err)
	}
	// Mkdir is affected by the caller's umask; explicitly make this parent
	// attacker-writable so the test does not depend on process-global state.
	if err := os.Chmod(realParent, 0o777); err != nil {
		t.Fatal(err)
	}
	linkedParent := filepath.Join(root, "linked")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Fatal(err)
	}

	s, err := Open(filepath.Join(linkedParent, "state.db"))
	if s != nil {
		_ = s.Close()
		t.Fatal("Open() returned a store through a symlink to an insecure parent")
	}
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Open() error = %v, want fail-closed parent symlink rejection", err)
	}
}

func TestEmptyCollectionsMarshalAsArrays(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	snap := testSnapshot()
	snap.Comments = []model.Comment{}
	snap.Post.CommentCount = 0
	snap.Completeness.DeclaredTotal = 0
	snap.Completeness.FetchedUnique = 0
	if err := s.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}

	loaded, err := s.GetThread(snap.Post.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertJSONArray(t, loaded.Comments)

	results, _, err := s.SearchComments(snap.Post.ID, "absent", 5)
	if err != nil {
		t.Fatal(err)
	}
	assertJSONArray(t, results)

	withComment := testSnapshot()
	withComment.Comments = withComment.Comments[:1]
	withComment.Post.CommentCount = 1
	withComment.Completeness.DeclaredTotal = 1
	withComment.Completeness.FetchedUnique = 1
	if err := s.SaveSnapshot(withComment); err != nil {
		t.Fatal(err)
	}
	ctx, err := s.GetCommentContext("t1_parent", 5)
	if err != nil {
		t.Fatal(err)
	}
	assertJSONArray(t, ctx.Ancestors)
	assertJSONArray(t, ctx.Replies)
}

func TestSearchCommentsReturnsNotFoundForMissingThread(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	results, _, err := s.SearchComments("t3_missing", "anything", 5)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("SearchComments() error = %v, want ErrNotFound", err)
	}
	if results != nil {
		t.Fatalf("SearchComments() results = %#v, want nil on error", results)
	}
}

func assertJSONArray(t *testing.T, value any) {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != "[]" {
		t.Errorf("JSON = %s, want []", encoded)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testSnapshot() model.Snapshot {
	now := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	score := 7
	return model.Snapshot{
		Post: model.Post{ID: "t3_abc123", Subreddit: "golang", Title: "Agent CLI", Body: "Question", Author: "op", Score: &score, CreatedAt: &now, Permalink: "https://www.reddit.com/r/golang/comments/abc123/agent_cli/", CommentCount: 3},
		Comments: []model.Comment{
			{ID: "t1_parent", ThreadID: "t3_abc123", ParentID: "t3_abc123", Depth: 0, Author: "alice", Body: "Popular opinion", Score: &score, CreatedAt: &now, Permalink: "https://www.reddit.com/r/golang/comments/abc123/agent_cli/parent/", Order: 0},
			{ID: "t1_child", ThreadID: "t3_abc123", ParentID: "t1_parent", Depth: 1, Author: "bob", Body: "Supporting reply", Score: &score, CreatedAt: &now, Permalink: "https://www.reddit.com/r/golang/comments/abc123/agent_cli/child/", Order: 1},
			{ID: "t1_deep", ThreadID: "t3_abc123", ParentID: "t1_child", Depth: 2, Author: "carol", Body: "Contrarian evidence", Score: &score, CreatedAt: &now, Permalink: "https://www.reddit.com/r/golang/comments/abc123/agent_cli/deep/", Order: 2},
		},
		SourceURL:    "https://www.reddit.com/r/golang/comments/abc123/agent_cli/",
		Sort:         "confidence",
		FetchedAt:    now,
		Completeness: model.Completeness{Complete: true, StopReason: "exhausted", DeclaredTotal: 3, FetchedUnique: 3},
	}
}
