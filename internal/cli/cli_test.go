package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prrcarvalho/reddit-agent/internal/client"
	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
	"github.com/prrcarvalho/reddit-agent/internal/store"
)

func TestSchemaEmitsMachineReadableCommandDiscovery(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"schema"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run() code=%d stderr=%s", code, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if got["schema"] != "reddit-agent/schema.v1" || got["ok"] != true {
		t.Fatalf("schema response = %#v", got)
	}
}

func TestThreadFetchSchemaDescribesPartialFailureEnvelope(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	if code := Run([]string{"schema", "thread.fetch"}, &stdout, io.Discard); code != 0 {
		t.Fatalf("Run() code=%d stdout=%s", code, stdout.String())
	}
	var got struct {
		Data struct {
			Command struct {
				Bounds       map[string]string `json:"bounds"`
				Completeness struct {
					StopReasons []struct {
						Name      string `json:"name"`
						ExitCode  int    `json:"exit_code"`
						Retryable bool   `json:"retryable"`
					} `json:"stop_reasons"`
				} `json:"completeness"`
				PartialFailure struct {
					ExitCode  int    `json:"exit_code"`
					Schema    string `json:"schema"`
					OK        bool   `json:"ok"`
					ErrorCode string `json:"error_code"`
				} `json:"partial_failure"`
			} `json:"command"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	partial := got.Data.Command.PartialFailure
	if partial.ExitCode != 5 || partial.Schema != "reddit-agent/thread.v1" || partial.OK || partial.ErrorCode != "partial_fetch" {
		t.Fatalf("partial failure contract = %#v", partial)
	}
	wantBounds := map[string]string{
		"max_comments": "durable unique-comment corpus across all requested sorts; each sort consumes a depth-first tree prefix with replies counted inline",
		"max_requests": "expansion requests shared across all requested sorts: continuation POSTs, then focused-comment recovery GETs",
		"max_bytes":    "decoded bytes per upstream HTTP response",
		"timeout":      "single deadline for the complete network retrieval",
		"limit":        "comment objects returned in the immediate JSON envelope; post and completeness metadata are always returned",
	}
	for key, want := range wantBounds {
		if got.Data.Command.Bounds[key] != want {
			t.Errorf("bound %s = %q, want %q", key, got.Data.Command.Bounds[key], want)
		}
	}
	if len(got.Data.Command.Completeness.StopReasons) == 0 {
		t.Fatal("thread.fetch schema omitted completeness stop reasons")
	}
	for _, reason := range got.Data.Command.Completeness.StopReasons {
		if !model.IsValidStopReason(reason.Name) {
			t.Errorf("thread.fetch schema exposes unrecognized stop reason %q", reason.Name)
		}
		if operational := isOperationallyPartial(reason.Name); operational != (reason.ExitCode == 5) {
			t.Errorf("stop reason %q schema exit=%d operational=%v", reason.Name, reason.ExitCode, operational)
		}
		if gotRetryable := isPartialRetryable(reason.Name); gotRetryable != reason.Retryable {
			t.Errorf("stop reason %q schema retryable=%v implementation=%v", reason.Name, reason.Retryable, gotRetryable)
		}
	}
}

func TestAllSortIsAcceptedForCompleteCorpusFetches(t *testing.T) {
	t.Parallel()
	if !validSort("all") {
		t.Fatal("validSort(all) = false")
	}
}

type recordingFetcher struct {
	fetchSort string
	fetchAll  bool
}

func (f *recordingFetcher) Fetch(_ context.Context, _ redditurl.Reference, sort string) (model.Snapshot, error) {
	f.fetchSort = sort
	return model.Snapshot{}, nil
}

func (f *recordingFetcher) FetchAll(_ context.Context, _ redditurl.Reference, _ []string) (model.Snapshot, error) {
	f.fetchAll = true
	return model.Snapshot{}, nil
}

func TestAllSortIsCaseInsensitiveAndDispatchesFetchAll(t *testing.T) {
	t.Parallel()
	fetcher := &recordingFetcher{}
	if _, err := fetchThread(context.Background(), fetcher, redditurl.Reference{}, "ALL"); err != nil {
		t.Fatal(err)
	}
	if !fetcher.fetchAll || fetcher.fetchSort != "" {
		t.Fatalf("FetchAll called=%v, Fetch sort=%q", fetcher.fetchAll, fetcher.fetchSort)
	}
}

func TestCommentsListSupportsDeterministicPaging(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	snap := testCLISnapshot()
	if err := s.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	s.Close()

	var stdout, stderr bytes.Buffer
	code := Run([]string{"--store", path, "comments", "list", "t3_abc123", "--offset", "1", "--limit", "1"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run() code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var got struct {
		Data struct {
			Comments []model.Comment `json:"comments"`
			Output   struct {
				Offset     int  `json:"offset"`
				NextOffset *int `json:"next_offset"`
				Truncated  bool `json:"truncated"`
			} `json:"output"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Data.Comments) != 1 || got.Data.Comments[0].ID != "t1_two" {
		t.Fatalf("comments = %#v", got.Data.Comments)
	}
	if got.Data.Output.Offset != 1 || got.Data.Output.NextOffset != nil || got.Data.Output.Truncated {
		t.Fatalf("output = %#v", got.Data.Output)
	}
}

func TestCommentsSearchMissingThreadReturnsStructuredNotFound(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"--store", path, "comments", "search", "t3_missing", "needle"}, &stdout, &stderr)
	if code != 3 {
		t.Fatalf("Run() code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var got struct {
		Schema string `json:"schema"`
		OK     bool   `json:"ok"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if got.Schema != "reddit-agent/error.v1" || got.OK || got.Error.Code != "thread_not_found" {
		t.Fatalf("response = %#v", got)
	}
}

func TestCommentsSearchEmptyResultsAreJSONArray(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSnapshot(testCLISnapshot()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Run([]string{"--store", path, "comments", "search", "t3_abc123", "absentword"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run() code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var got struct {
		Data struct {
			Results json.RawMessage `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if string(got.Data.Results) != "[]" {
		t.Fatalf("results = %s, want []", got.Data.Results)
	}
}

func TestCommentsSearchRejectsEmptyOrOversizedQueriesBeforeOpeningStore(t *testing.T) {
	t.Parallel()
	for _, query := range []string{"   ", strings.Repeat("x", 4097), string([]byte{0xff})} {
		var stdout bytes.Buffer
		code := Run([]string{"--store", filepath.Join(t.TempDir(), "missing", "state.db"), "comments", "search", "t3_abc123", query}, &stdout, io.Discard)
		if code != 2 {
			t.Fatalf("Run(query length %d) code=%d stdout=%s", len(query), code, stdout.String())
		}
		var got struct {
			Error errorBody `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Error.Code != "invalid_query" {
			t.Fatalf("error=%#v, want invalid_query", got.Error)
		}
	}
}

func testCLISnapshot() model.Snapshot {
	now := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	score := 1
	return model.Snapshot{
		Post: model.Post{ID: "t3_abc123", Subreddit: "golang", Title: "Thread", Body: "Question", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/"},
		Comments: []model.Comment{
			{ID: "t1_one", ThreadID: "t3_abc123", ParentID: "t3_abc123", Body: "one", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/one/", Order: 0},
			{ID: "t1_two", ThreadID: "t3_abc123", ParentID: "t3_abc123", Body: "two", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/two/", Order: 1},
		},
		SourceURL: "https://www.reddit.com/r/golang/comments/abc123/thread/", Sort: "confidence", FetchedAt: now,
		Completeness: model.Completeness{Complete: true, StopReason: "exhausted", DeclaredTotal: 2, FetchedUnique: 2},
	}
}

func TestThreadShowUsesStoreAndReportsOutputTruncation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	score := 1
	snap := model.Snapshot{
		Post: model.Post{ID: "t3_abc123", Subreddit: "golang", Title: "Thread", Body: "Question", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/"},
		Comments: []model.Comment{
			{ID: "t1_one", ThreadID: "t3_abc123", ParentID: "t3_abc123", Body: "one", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/one/", Order: 0},
			{ID: "t1_two", ThreadID: "t3_abc123", ParentID: "t3_abc123", Body: "two", Score: &score, Permalink: "https://www.reddit.com/r/golang/comments/abc123/thread/two/", Order: 1},
		},
		SourceURL: "https://www.reddit.com/r/golang/comments/abc123/thread/", Sort: "confidence", FetchedAt: now,
		Completeness: model.Completeness{Complete: true, StopReason: "exhausted", DeclaredTotal: 2, FetchedUnique: 2},
	}
	if err := s.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	s.Close()

	var stdout, stderr bytes.Buffer
	code := Run([]string{"--store", path, "thread", "show", "t3_abc123", "--limit", "1"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("Run() code=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var got struct {
		Schema string `json:"schema"`
		OK     bool   `json:"ok"`
		Data   struct {
			Origin   string          `json:"origin"`
			Comments []model.Comment `json:"comments"`
			Output   struct {
				Returned  int  `json:"returned"`
				Truncated bool `json:"truncated"`
			} `json:"output"`
			Completeness model.Completeness `json:"completeness"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data.Origin != "store" || len(got.Data.Comments) != 1 || got.Data.Output.Returned != 1 || !got.Data.Output.Truncated {
		t.Fatalf("response = %#v", got)
	}
	if !got.Data.Completeness.Complete || got.Data.Completeness.FetchedUnique != 2 {
		t.Fatalf("completeness changed by output limit: %#v", got.Data.Completeness)
	}
}

func TestInvalidCommandReturnsStructuredError(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"thread", "fetch", "https://example.com/nope"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("Run() code=%d", code)
	}
	var got struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if got.OK || got.Error.Code != "invalid_url" {
		t.Fatalf("error response = %#v", got)
	}
}

func TestPublicErrorsDoNotEchoURLsPathsOrTransportCauses(t *testing.T) {
	t.Parallel()

	t.Run("invalid URL", func(t *testing.T) {
		const secret = "do-not-echo-url-secret"
		var stdout, stderr bytes.Buffer
		code := Run([]string{"thread", "fetch", "https://example.com/nope?access_token=" + secret}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("Run() code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("invalid URL error leaked input: stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
	})

	t.Run("fetch failure", func(t *testing.T) {
		const secret = "do-not-echo-transport-secret"
		var stdout bytes.Buffer
		err := errors.New("GET https://www.reddit.com/thread?token=" + secret + ": connection reset")
		if code := writeFetchFailure(&stdout, false, err, "t3_abc123"); code != 4 {
			t.Fatalf("writeFetchFailure() code=%d stdout=%s", code, stdout.String())
		}
		if strings.Contains(stdout.String(), secret) || strings.Contains(stdout.String(), "https://") || strings.Contains(stdout.String(), "connection reset") {
			t.Fatalf("fetch error leaked transport cause: %s", stdout.String())
		}
	})

	t.Run("store path", func(t *testing.T) {
		const secret = "do-not-echo-store-path-secret"
		root := t.TempDir()
		realParent := filepath.Join(root, "real")
		if err := os.Mkdir(realParent, 0o700); err != nil {
			t.Fatal(err)
		}
		linkedParent := filepath.Join(root, secret)
		if err := os.Symlink(realParent, linkedParent); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"--store", filepath.Join(linkedParent, "state.db"), "status"}, &stdout, &stderr)
		if code != 6 {
			t.Fatalf("Run() code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("store error leaked path: stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		const secret = "do-not-echo-flag-secret"
		var stdout, stderr bytes.Buffer
		code := Run([]string{"thread", "show", "t3_abc123", "--" + secret}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("Run() code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("unknown flag error leaked input: stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
	})
}

func TestVersionRejectsExtraArguments(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	if code := Run([]string{"version", "unexpected"}, &stdout, io.Discard); code != 2 {
		t.Fatalf("Run() code=%d stdout=%s", code, stdout.String())
	}
	var got envelope
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Schema != "reddit-agent/error.v1" {
		t.Fatalf("response=%#v", got)
	}
}

type errorWriter struct{ err error }

func (w errorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestJSONWriteFailureReturnsInternalError(t *testing.T) {
	t.Parallel()
	want := errors.New("writer failed")
	for _, args := range [][]string{{"schema"}, {"not-a-command"}} {
		if code := Run(args, errorWriter{err: want}, io.Discard); code != 70 {
			t.Errorf("Run(%q) code=%d, want 70", args, code)
		}
	}
}

func TestJSONEncodingFailureReturnsInternalError(t *testing.T) {
	t.Parallel()
	code := writeEnvelope(io.Discard, false, 0, envelope{Schema: "test.v1", OK: true, Data: make(chan int)})
	if code != 70 {
		t.Fatalf("writeEnvelope() code=%d, want 70", code)
	}
}

func TestOperationallyPartialFetchUsesFailureEnvelopeWithData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason    string
		retryable bool
	}{
		{reason: "expansion_transient", retryable: true},
		{reason: "expansion_transient_across_sorts", retryable: true},
		{reason: "transient_failure_across_sorts", retryable: true},
		{reason: "deadline", retryable: true},
		{reason: "deadline_across_sorts", retryable: true},
		{reason: "partial_across_sorts", retryable: true},
		{reason: "expansion_schema", retryable: false},
		{reason: "expansion_schema_across_sorts", retryable: false},
		{reason: "schema_failure_across_sorts", retryable: false},
		{reason: "expansion_permanent", retryable: false},
		{reason: "expansion_permanent_across_sorts", retryable: false},
		{reason: "permanent_failure_across_sorts", retryable: false},
		{reason: "unsafe_continuation", retryable: false},
		{reason: "unsafe_continuation_across_sorts", retryable: false},
		{reason: "orphaned_comments", retryable: false},
		{reason: "orphaned_comments_across_sorts", retryable: false},
	} {
		tc := tc
		t.Run(tc.reason, func(t *testing.T) {
			snap := testCLISnapshot()
			snap.Completeness.Complete = false
			snap.Completeness.StopReason = tc.reason
			var stdout bytes.Buffer
			code := writeFetchResult(&stdout, false, snap, 100)
			if code != 5 {
				t.Fatalf("writeFetchResult() code=%d, want 5", code)
			}
			var got struct {
				Schema string `json:"schema"`
				OK     bool   `json:"ok"`
				Data   struct {
					Origin       string          `json:"origin"`
					Comments     []model.Comment `json:"comments"`
					Completeness struct {
						StopReason string `json:"stop_reason"`
					} `json:"completeness"`
				} `json:"data"`
				Error struct {
					Code      string `json:"code"`
					Retryable bool   `json:"retryable"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
			}
			if got.Schema != "reddit-agent/thread.v1" || got.OK || got.Error.Code != "partial_fetch" || got.Error.Retryable != tc.retryable {
				t.Fatalf("failure envelope = %#v, want retryable=%v", got, tc.retryable)
			}
			if got.Data.Origin != "network" || len(got.Data.Comments) != len(snap.Comments) || got.Data.Completeness.StopReason != tc.reason {
				t.Fatalf("partial data = %#v", got.Data)
			}
		})
	}
}

func TestSchemaListsVersionAndEveryThreadFetchBound(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	if code := Run([]string{"schema"}, &stdout, io.Discard); code != 0 {
		t.Fatalf("Run() code=%d stdout=%s", code, stdout.String())
	}
	var got struct {
		Data struct {
			Commands []struct {
				Name  string `json:"name"`
				Usage string `json:"usage"`
			} `json:"commands"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var sawVersion, sawFetch bool
	for _, command := range got.Data.Commands {
		switch command.Name {
		case "version":
			sawVersion = true
		case "thread.fetch":
			sawFetch = strings.Contains(command.Usage, "--max-bytes")
		}
	}
	if !sawVersion || !sawFetch {
		t.Fatalf("schema discovery missing version=%v or thread.fetch --max-bytes=%v: %#v", sawVersion, sawFetch, got.Data.Commands)
	}
}

type blockingFetcher struct{}

func (blockingFetcher) Fetch(ctx context.Context, _ redditurl.Reference, _ string) (model.Snapshot, error) {
	<-ctx.Done()
	return model.Snapshot{}, ctx.Err()
}

func (blockingFetcher) FetchAll(ctx context.Context, _ redditurl.Reference, _ []string) (model.Snapshot, error) {
	<-ctx.Done()
	return model.Snapshot{}, ctx.Err()
}

func TestFetchThreadHonorsCommandContextDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := fetchThread(ctx, blockingFetcher{}, redditurl.Reference{}, "all")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetchThread() error=%v, want deadline exceeded", err)
	}
}

func TestFetchFailureClassificationIsDeterministic(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		err       error
		exit      int
		code      string
		retryable bool
	}{
		{name: "deadline", err: context.DeadlineExceeded, exit: 4, code: "deadline_exceeded", retryable: true},
		{name: "schema", err: client.ErrUpstreamSchema, exit: 7, code: "upstream_schema_drift", retryable: false},
		{name: "permanent", err: client.ErrPermanent, exit: 4, code: "fetch_failed", retryable: false},
		{name: "transient", err: errors.New("connection reset"), exit: 4, code: "fetch_failed", retryable: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			if code := writeFetchFailure(&stdout, false, tc.err, "t3_abc123"); code != tc.exit {
				t.Fatalf("exit=%d, want %d", code, tc.exit)
			}
			var got struct {
				Error errorBody `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Error.Code != tc.code || got.Error.Retryable != tc.retryable {
				t.Fatalf("error=%#v, want code=%q retryable=%v", got.Error, tc.code, tc.retryable)
			}
		})
	}
}

func TestDoctorFailureIncludesStructuredError(t *testing.T) {
	t.Parallel()
	var stdout bytes.Buffer
	checks := []map[string]any{{"name": "sqlite_quick_check", "ok": false}}
	const secret = "do-not-echo-sqlite-detail"
	if code := writeDoctorResult(&stdout, false, checks, errors.New("database malformed: "+secret)); code != 6 {
		t.Fatalf("exit=%d, want 6", code)
	}
	var got struct {
		OK    bool      `json:"ok"`
		Error errorBody `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.Error.Code != "doctor_failed" || got.Error.Retryable {
		t.Fatalf("doctor response=%#v", got)
	}
	if strings.Contains(stdout.String(), secret) {
		t.Fatalf("doctor error leaked SQLite details: %s", stdout.String())
	}
}
