package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
)

const (
	testBaseURL     = "https://reddit.test"
	attackerBaseURL = "https://attacker.test"
)

type handlerTransport struct {
	handler http.Handler
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, req)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return recorder.Result(), nil
}

func clientForHandler(opts Options, handler http.Handler) *Client {
	opts.BaseURL = testBaseURL
	c := New(opts)
	c.http.Transport = handlerTransport{handler: handler}
	return c
}

func TestFetchSolvesChallengeAndExpandsComments(t *testing.T) {
	t.Parallel()
	page := mustFixture(t, "../shreddit/testdata/thread.html")
	more := mustFixture(t, "../shreddit/testdata/more.html")
	var challengeSolved, moreCalled bool

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/r/golang/comments/abc123/a_useful_thread/" && r.URL.Query().Get("js_challenge") == "":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `<!doctype html><title>Reddit - Please wait for verification</title><script>var n=(await(async e=>e+e)("abcd1234"));</script><form><input name="js_challenge" value="1"><input name="token" value="token-1"><input name="jsc_orig_r" value=""></form>`)
		case r.URL.Path == "/r/golang/comments/abc123/a_useful_thread/":
			if r.URL.Query().Get("solution") != "abcd1234abcd1234" || r.URL.Query().Get("token") != "token-1" {
				http.Error(w, "bad challenge solution", http.StatusForbidden)
				return
			}
			challengeSolved = true
			w.Header().Set("Content-Type", "text/html")
			// Reddit can leave this field name in an otherwise valid solved page.
			// Challenge recognition must require the full verification signature.
			io.WriteString(w, page+`<input type="hidden" name="js_challenge" value="0">`)
		case r.URL.Path == "/svc/shreddit/comments/r/golang/abc123":
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, page)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			if err := r.ParseForm(); err != nil || r.Form.Get("cursor") != "cursor-one" {
				http.Error(w, "bad cursor", http.StatusBadRequest)
				return
			}
			moreCalled = true
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, more)
		default:
			http.NotFound(w, r)
		}
	})

	ref, err := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/a_useful_thread/")
	if err != nil {
		t.Fatal(err)
	}
	c := clientForHandler(Options{Timeout: 5 * time.Second, MaxComments: 100, MaxRequests: 10, MaxBytes: 1 << 20}, handler)
	got, err := c.Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !challengeSolved || !moreCalled {
		t.Fatalf("challengeSolved=%v moreCalled=%v", challengeSolved, moreCalled)
	}
	if len(got.Comments) != 4 {
		t.Fatalf("len(Comments) = %d", len(got.Comments))
	}
	if !got.Completeness.Complete || got.Completeness.StopReason != "exhausted" {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
	if got.Comments[2].ParentID != "t1_parent" || got.Comments[3].ParentID != "t1_expanded" {
		t.Fatalf("expanded parents = %q, %q", got.Comments[2].ParentID, got.Comments[3].ParentID)
	}
}

func TestFetchKeepsNestedRepliesPresentOnlyOnPostPage(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="3">` +
		`<shreddit-comment-tree post-id="t3_abc123" totalcomments="3">` +
		`<shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_child"><shreddit-comment thingid="t1_pageonly"></shreddit-comment></shreddit-comment></shreddit-comment>` +
		`</shreddit-comment-tree></shreddit-post>`
	partial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="3">` +
		`<shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_child"></shreddit-comment></shreddit-comment>` +
		`</shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, partial)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/page_reply/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"t1_parent", "t1_child", "t1_pageonly"}
	if len(got.Comments) != len(want) {
		t.Fatalf("comments=%#v, want ids %v", got.Comments, want)
	}
	for i, id := range want {
		if got.Comments[i].ID != id || got.Comments[i].Order != i {
			t.Fatalf("comment[%d]=%#v, want id=%s order=%d", i, got.Comments[i], id, i)
		}
	}
	if !got.Completeness.Complete {
		t.Fatalf("Completeness=%#v, want complete merged corpus", got.Completeness)
	}
}

func TestFetchUsesFocusedCommentPermalink(t *testing.T) {
	t.Parallel()
	var focusedPageRequested bool
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"><shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_reply"></shreddit-comment></shreddit-comment></shreddit-comment-tree></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_parent"></shreddit-comment></shreddit-comment-tree>`)
			return
		}
		focusedPageRequested = r.URL.Path == "/r/golang/comments/abc123/comment/parent/"
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/focused/parent/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if !focusedPageRequested {
		t.Fatal("Fetch did not request the focused comment permalink")
	}
	if len(got.Comments) != 2 || got.Comments[1].ID != "t1_reply" {
		t.Fatalf("Comments=%#v, want focused-page reply", got.Comments)
	}
}

func TestFetchAllUnionsCommentsAcrossSorts(t *testing.T) {
	t.Parallel()
	page := `<!doctype html><html><body><shreddit-post id="t3_abc123" subreddit-name="golang" post-title="Across sorts" permalink="/r/golang/comments/abc123/across_sorts/" comment-count="3"></shreddit-post></body></html>`
	fragment := func(ids ...string) string {
		var b strings.Builder
		b.WriteString(`<shreddit-comment-tree post-id="t3_abc123" totalcomments="3">`)
		for _, id := range ids {
			fmt.Fprintf(&b, `<shreddit-comment thingid="t1_%s" author="agent"><div slot="comment"><p>%s opinion</p></div></shreddit-comment>`, id, id)
		}
		b.WriteString(`</shreddit-comment-tree>`)
		return b.String()
	}
	seenSorts := map[string]int{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/r/golang/comments/abc123/across_sorts/":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		case "/svc/shreddit/comments/r/golang/abc123":
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html; charset=utf-8")
			sort := r.URL.Query().Get("sort")
			seenSorts[sort]++
			switch sort {
			case "confidence":
				io.WriteString(w, fragment("one", "two"))
			case "new":
				io.WriteString(w, fragment("two", "three"))
			default:
				http.Error(w, "unexpected sort", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/across_sorts/")
	c := clientForHandler(Options{Timeout: time.Second, MaxComments: 100, MaxRequests: 10, MaxBytes: 1 << 20}, handler)
	got, err := c.FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if seenSorts["confidence"] != 1 || seenSorts["new"] != 1 {
		t.Fatalf("seenSorts = %#v", seenSorts)
	}
	if got.Sort != "all" || len(got.Comments) != 3 {
		t.Fatalf("snapshot sort=%q comments=%#v", got.Sort, got.Comments)
	}
	if got.Comments[0].ID != "t1_one" || got.Comments[1].ID != "t1_two" || got.Comments[2].ID != "t1_three" {
		t.Fatalf("comment order = %#v", got.Comments)
	}
	if !got.Completeness.Complete || got.Completeness.StopReason != "exhausted_across_sorts" || got.Completeness.FetchedUnique != 3 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchAllOrdersLaterSortRepliesUnderTheirParent(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="4"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if r.URL.Query().Get("sort") == "new" {
				io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4"><shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_reply"><shreddit-comment thingid="t1_nested"></shreddit-comment></shreddit-comment></shreddit-comment></shreddit-comment-tree>`)
				return
			}
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4"><shreddit-comment thingid="t1_parent"></shreddit-comment><shreddit-comment thingid="t1_sibling"></shreddit-comment></shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/tree_order/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"t1_parent", "t1_reply", "t1_nested", "t1_sibling"}
	if len(got.Comments) != len(want) {
		t.Fatalf("comments=%#v, want ids %v", got.Comments, want)
	}
	for i, id := range want {
		if got.Comments[i].ID != id || got.Comments[i].Order != i {
			t.Fatalf("comment[%d]=%#v, want id=%s order=%d", i, got.Comments[i], id, i)
		}
	}
}

func TestFetchAllRecoversNestedRepliesFromFocusedParentPages(t *testing.T) {
	t.Parallel()
	postPage := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="4"></shreddit-post>`
	initialTree := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4">` +
		`<shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_child"></shreddit-comment></shreddit-comment>` +
		`<shreddit-comment thingid="t1_sibling"></shreddit-comment></shreddit-comment-tree>`
	focusedTree := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="4">` +
		`<shreddit-comment-tree post-id="t3_abc123">` +
		`<shreddit-comment thingid="t1_child" parentid="t1_parent" depth="0"><shreddit-comment thingid="t1_missing" parentid="t1_child" depth="1"></shreddit-comment></shreddit-comment>` +
		`</shreddit-comment-tree></shreddit-post>`
	var focusedChild bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initialTree)
		case r.URL.Path == "/r/golang/comments/abc123/comment/child/":
			focusedChild = true
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, focusedTree)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, postPage)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/recover/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"t1_parent", "t1_child", "t1_missing", "t1_sibling"}
	if !focusedChild {
		t.Fatal("FetchAll did not request the focused child page")
	}
	if len(got.Comments) != len(want) {
		t.Fatalf("comments=%#v, want ids %v", got.Comments, want)
	}
	for i, id := range want {
		if got.Comments[i].ID != id || got.Comments[i].Order != i {
			t.Fatalf("comment[%d]=%#v, want id=%s order=%d", i, got.Comments[i], id, i)
		}
	}
	if got.Comments[2].Depth != 2 {
		t.Fatalf("recovered depth=%d, want global depth 2", got.Comments[2].Depth)
	}
	if !got.Completeness.Complete || got.Completeness.StopReason != "exhausted_across_sorts" {
		t.Fatalf("Completeness=%#v, want recovered complete corpus", got.Completeness)
	}
}

func TestFetchAllSkipsConflictingFocusedPageAndContinues(t *testing.T) {
	t.Parallel()
	postPage := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="3"></shreddit-post>`
	initialTree := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="3"><shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_child"></shreddit-comment></shreddit-comment></shreddit-comment-tree>`
	conflictingParentPage := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="3"><shreddit-comment-tree post-id="t3_abc123"><shreddit-comment thingid="t1_parent" parentid="t1_wrong" depth="1"></shreddit-comment></shreddit-comment-tree></shreddit-post>`
	childPage := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="3"><shreddit-comment-tree post-id="t3_abc123"><shreddit-comment thingid="t1_child" parentid="t1_parent" depth="1"><shreddit-comment thingid="t1_reply" parentid="t1_child" depth="2"></shreddit-comment></shreddit-comment></shreddit-comment-tree></shreddit-post>`
	var childRequested bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initialTree)
		case r.URL.Path == "/r/golang/comments/abc123/comment/parent/":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, conflictingParentPage)
		case r.URL.Path == "/r/golang/comments/abc123/comment/child/":
			childRequested = true
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, childPage)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, postPage)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/recover_conflict/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence"})
	if err != nil {
		t.Fatal(err)
	}
	if !childRequested || len(got.Comments) != 3 || got.Comments[2].ID != "t1_reply" {
		t.Fatalf("childRequested=%v Comments=%#v", childRequested, got.Comments)
	}
}

func TestFetchAllDoesNotClaimCompleteWhenCrossSortUnionHitsObjectLimit(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="3"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if r.URL.Query().Get("sort") == "new" {
				io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="3"><shreddit-comment thingid="t1_three"></shreddit-comment></shreddit-comment-tree>`)
				return
			}
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="3"><shreddit-comment thingid="t1_one"></shreddit-comment><shreddit-comment thingid="t1_two"></shreddit-comment></shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/union_limit/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 2}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Completeness.Complete || got.Completeness.StopReason != "max_comments_across_sorts" || len(got.Comments) != 2 {
		t.Fatalf("Snapshot=%#v, want explicit cross-sort object-limit stop", got)
	}
}

func TestFetchStopsAtExplicitRequestBudget(t *testing.T) {
	t.Parallel()
	page := mustFixture(t, "../shreddit/testdata/thread.html")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/") {
			t.Fatal("more-comments request exceeded zero budget")
		}
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
		} else {
			w.Header().Set("Content-Type", "text/html")
		}
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/a_useful_thread/")
	c := clientForHandler(Options{Timeout: time.Second, MaxComments: 100, MaxRequests: 0, MaxBytes: 1 << 20}, handler)
	got, err := c.Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if got.Completeness.Complete || got.Completeness.StopReason != "max_requests" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchContinuesAfterMalformedContinuation(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2">` +
		`<shreddit-comment thingid="t1_one"></shreddit-comment>` +
		`<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="bad"></faceplate-partial>` +
		`<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="good"></faceplate-partial>` +
		`</shreddit-comment-tree>`
	var goodCalled bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if r.Form.Get("cursor") == "bad" {
				io.WriteString(w, `<html><body>changed upstream</body></html>`)
				return
			}
			goodCalled = true
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_two"></shreddit-comment></shreddit-comment-tree>`)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/continue/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 10}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if !goodCalled || len(got.Comments) != 2 || got.Comments[1].ID != "t1_two" {
		t.Fatalf("goodCalled=%v Comments=%#v", goodCalled, got.Comments)
	}
	if got.Completeness.StopReason != "expansion_schema" || got.Completeness.FailedMore != 1 || got.Completeness.MoreSucceeded != 1 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness=%#v", got.Completeness)
	}
}

func TestFetchRejectsUnsafePlaceholderTargets(t *testing.T) {
	t.Parallel()
	var attacked bool
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" post-title="Safe" permalink="/r/golang/comments/abc123/safe/" comment-count="1"></shreddit-post>`
	fragment := fmt.Sprintf(`<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="%s/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1"><input name="cursor" value="secret"></faceplate-partial></shreddit-comment-tree>`, attackerBaseURL)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "attacker.test" {
			attacked = true
		}
		switch r.URL.Path {
		case "/r/golang/comments/abc123/safe/":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		case "/svc/shreddit/comments/r/golang/abc123":
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			http.NotFound(w, r)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/safe/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if attacked {
		t.Fatal("Fetch followed a cross-origin placeholder")
	}
	if got.Completeness.StopReason != "unsafe_continuation" || got.Completeness.FailedMore != 1 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestPostMoreRejectsNoncanonicalAndTraversalPaths(t *testing.T) {
	t.Parallel()
	var requests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
		io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"></shreddit-comment-tree>`)
	})
	c := clientForHandler(Options{}, handler)
	for _, path := range []string{
		testBaseURL + "/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1",
		"/login",
		"/svc/shreddit/comments/r/golang/abc123",
		"//example.test/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1",
		"/svc/shreddit/more-comments/../login",
		"/svc/shreddit/more-comments/%2e%2e/login",
		"/svc/shreddit/more-comments/abc/./next",
		"/svc/shreddit/more-comments/abc\\..\\login",
		"/svc/shreddit/more-comments/abc%5c..%5clogin",
		"/svc/shreddit/more-comments/abc%2flogin",
		"/svc/shreddit/more-comments//abc",
		"/svc/shreddit/more-comments/%61bc123",
		"/svc/shreddit/more-comments/",
		"/svc/shreddit/more-comments/rust/t3_abc123?sort=CONFIDENCE&startingDepth=1",
		"/svc/shreddit/more-comments/golang/t3_other?sort=CONFIDENCE&startingDepth=1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=NEW&startingDepth=1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&unknown=0",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=0,0",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=-1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=word",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=0&commentParentPositions=1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentPositionOffset=1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=0&commentPositionOffset=-1",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=0&commentPositionOffset=word",
		"/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1&commentParentPositions=0&commentPositionOffset=1&commentPositionOffset=2",
	} {
		_, err := c.postMore(context.Background(), model.Placeholder{Path: path, Cursor: "cursor"}, "https://www.reddit.com/", "golang", "t3_abc123", "confidence")
		if err == nil {
			t.Fatalf("postMore accepted unsafe path %q", path)
		}
	}
	if requests != 0 {
		t.Fatalf("unsafe paths resulted in %d requests", requests)
	}
}

func TestPostMoreRejectsContinuationRedirect(t *testing.T) {
	t.Parallel()
	var outsideRoute bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/svc/shreddit/more-comments/golang/t3_abc123" {
			http.Redirect(w, r, "/svc/shreddit/more-comments/rust/t3_other?sort=NEW&startingDepth=1", http.StatusTemporaryRedirect)
			return
		}
		outsideRoute = true
		w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
		io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"></shreddit-comment-tree>`)
	})

	c := clientForHandler(Options{}, handler)
	_, err := c.postMore(context.Background(), model.Placeholder{Path: "/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1", Cursor: "cursor", Depth: 1}, "https://www.reddit.com/", "golang", "t3_abc123", "confidence")
	if err == nil {
		t.Fatal("postMore accepted a redirect outside the continuation route")
	}
	if outsideRoute {
		t.Fatal("redirect caused a continuation request outside the allowed route")
	}
}

func TestPostMoreAcceptsRedditCommentPositionParameters(t *testing.T) {
	t.Parallel()
	var called bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
		io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"></shreddit-comment-tree>`)
	})
	c := clientForHandler(Options{}, handler)
	path := "/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=3&commentPositionOffset=1&commentParentPositions=0,0,0"
	if _, err := c.postMore(context.Background(), model.Placeholder{Path: path, Cursor: "cursor", Depth: 3}, "https://www.reddit.com/", "golang", "t3_abc123", "confidence"); err != nil {
		t.Fatalf("postMore rejected Reddit comment position parameters: %v", err)
	}
	if !called {
		t.Fatal("postMore rejected the continuation before sending it")
	}
}

func TestPostMoreClassifiesWallShapedRedirectAsUnsafe(t *testing.T) {
	t.Parallel()
	var followed bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/svc/shreddit/more-comments/golang/t3_abc123" {
			followed = true
		}
		w.Header().Set("Location", "/login")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusTemporaryRedirect)
		io.WriteString(w, `<!doctype html><title>Reddit - Please wait for verification</title><form action="/?js_challenge=changed"></form>`)
	})

	c := clientForHandler(Options{MaxBytes: 8}, handler)
	_, err := c.postMore(context.Background(), model.Placeholder{Path: "/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&startingDepth=1", Cursor: "cursor", Depth: 1}, "https://www.reddit.com/", "golang", "t3_abc123", "confidence")
	if err == nil || !errors.Is(err, ErrUnsafeContinuation) || IsRetryable(err) {
		t.Fatalf("error=%v unsafe=%v retryable=%v, want non-retryable unsafe continuation", err, errors.Is(err, ErrUnsafeContinuation), IsRetryable(err))
	}
	if followed {
		t.Fatal("wall-shaped continuation redirect was followed")
	}
}

func TestFetchClassifiesCrossOriginContinuationRedirectAsUnsafe(t *testing.T) {
	t.Parallel()
	var attacked bool
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" permalink="/r/golang/comments/abc123/redirect/" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "attacker.test" {
			attacked = true
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			w.Header().Set("Location", attackerBaseURL+"/collect")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/redirect/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if attacked {
		t.Fatal("cross-origin continuation redirect target received a request")
	}
	if got.Completeness.StopReason != "unsafe_continuation" || got.Completeness.FailedMore != 1 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness=%#v, want an unresolved unsafe continuation", got.Completeness)
	}
}

func TestFetchRejectsContinuationDepthMismatchBeforePosting(t *testing.T) {
	t.Parallel()
	var moreRequests int
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" permalink="/r/golang/comments/abc123/depth/" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=9"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			moreRequests++
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/depth/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if moreRequests != 0 || got.Completeness.StopReason != "unsafe_continuation" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("moreRequests=%d Completeness=%#v", moreRequests, got.Completeness)
	}
}

func TestFetchRejectsCrossOriginRedirect(t *testing.T) {
	t.Parallel()
	var attacked bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "attacker.test" {
			attacked = true
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<shreddit-post id="t3_abc123" subreddit-name="golang"></shreddit-post>`)
			return
		}
		http.Redirect(w, r, attackerBaseURL+r.URL.Path, http.StatusFound)
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/redirect/")
	_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil {
		t.Fatal("Fetch followed a cross-origin redirect")
	}
	if attacked {
		t.Fatal("redirect target received a request")
	}
}

func TestFetchRejectsSameHostRedirectWithUserinfo(t *testing.T) {
	t.Parallel()
	var followed bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.User != nil {
			followed = true
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<shreddit-post id="t3_abc123" subreddit-name="golang"></shreddit-post>`)
			return
		}
		http.Redirect(w, r, "https://user:password@reddit.test"+r.URL.Path, http.StatusFound)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/redirect_userinfo/")
	_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || !errors.Is(err, ErrPermanent) || followed {
		t.Fatalf("Fetch() error=%v permanent=%v followed=%v", err, errors.Is(err, ErrPermanent), followed)
	}
}

func TestFetchValidatesResponseTypeAndFragment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		fragment    string
	}{
		{name: "wrong content type", contentType: "text/html", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"></shreddit-comment-tree>`},
		{name: "unrecognized", contentType: "text/vnd.reddit.partial+html", fragment: `<html><body>upstream changed</body></html>`},
		{name: "empty", contentType: "text/vnd.reddit.partial+html", fragment: ``},
		{name: "challenge", contentType: "text/vnd.reddit.partial+html", fragment: `<title>Please wait for verification</title><form action="/?js_challenge=1"></form>`},
		{name: "login", contentType: "text/vnd.reddit.partial+html", fragment: `<form action="/login"><input name="username"><input name="password"></form>`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := `<shreddit-post id="t3_abc123" subreddit-name="golang" post-title="Validation" comment-count="1"><shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_page"><div slot="comment">embedded fallback must not be used</div></shreddit-comment></shreddit-comment-tree></shreddit-post>`
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
					w.Header().Set("Content-Type", tc.contentType)
					io.WriteString(w, tc.fragment)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, page)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/validation/")
			if _, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence"); err == nil {
				t.Fatalf("Fetch accepted %s", tc.name)
			}
		})
	}
}

func TestFetchRejectsWrongPageContentType(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, `<shreddit-post id="t3_abc123" subreddit-name="golang"></shreddit-post>`)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/content_type/")
	if _, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence"); err == nil {
		t.Fatal("Fetch accepted a non-HTML post page")
	}
}

func TestFetchValidatesRequestedPostIdentity(t *testing.T) {
	t.Parallel()
	for _, post := range []string{
		`<shreddit-post id="t3_other" subreddit-name="golang"></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="rust"></shreddit-post>`,
	} {
		post := post
		t.Run(post, func(t *testing.T) {
			t.Parallel()
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, post)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/identity/")
			if _, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence"); err == nil {
				t.Fatal("Fetch accepted mismatched post identity")
			}
		})
	}
}

func TestFetchEnforcesMaxCommentsOnInitialAndExpansionBatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		initial  string
		more     string
		wantMore bool
	}{
		{
			name:    "initial",
			initial: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="3">` + commentsHTML("one", "two", "three") + `</shreddit-comment-tree>`,
		},
		{
			name:     "expansion",
			initial:  `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4">` + commentsHTML("one") + `<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`,
			more:     `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4">` + commentsHTML("two", "three", "four") + `</shreddit-comment-tree>`,
			wantMore: true,
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="4"></shreddit-post>`
			var moreCalled bool
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
					w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
					io.WriteString(w, tc.initial)
				case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
					moreCalled = true
					w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
					io.WriteString(w, tc.more)
				default:
					w.Header().Set("Content-Type", "text/html")
					io.WriteString(w, page)
				}
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/cap/")
			got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 2, MaxRequests: 2}, handler).Fetch(context.Background(), ref, "confidence")
			if err != nil {
				t.Fatalf("Fetch() error = %v", err)
			}
			if len(got.Comments) != 2 || got.Completeness.Complete || got.Completeness.StopReason != "max_comments" {
				t.Fatalf("comments=%d completeness=%#v", len(got.Comments), got.Completeness)
			}
			if moreCalled != tc.wantMore {
				t.Fatalf("moreCalled=%v, want %v", moreCalled, tc.wantMore)
			}
		})
	}
}

func TestFetchExpandsRepliesInlineBeforeLaterTopLevelComments(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="5"></shreddit-post>`
	initial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="5">` +
		`<shreddit-comment thingid="t1_a"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1&amp;commentParentPositions=0"><input name="cursor" value="replies-a"></faceplate-partial></shreddit-comment>` +
		`<shreddit-comment thingid="t1_b"></shreddit-comment>` +
		`<shreddit-comment thingid="t1_c"></shreddit-comment>` +
		`</shreddit-comment-tree>`
	more := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="5">` +
		`<shreddit-comment thingid="t1_a1"><shreddit-comment thingid="t1_a2"></shreddit-comment></shreddit-comment>` +
		`</shreddit-comment-tree>`
	var moreCalled bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			moreCalled = true
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, more)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initial)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/ordered/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 3, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if !moreCalled {
		t.Fatal("Fetch did not expand the earlier comment's replies before consuming the object limit")
	}
	want := []string{"t1_a", "t1_a1", "t1_a2"}
	if len(got.Comments) != len(want) {
		t.Fatalf("comment count=%d, want %d: %#v", len(got.Comments), len(want), got.Comments)
	}
	for i, id := range want {
		if got.Comments[i].ID != id || got.Comments[i].Order != i {
			t.Fatalf("comment[%d]=%#v, want id=%s order=%d", i, got.Comments[i], id, i)
		}
	}
	if got.Completeness.StopReason != "max_comments" || got.Completeness.FetchedUnique != 3 || got.Completeness.MoreAttempted != 1 || got.Completeness.MoreSucceeded != 1 {
		t.Fatalf("Completeness=%#v", got.Completeness)
	}
}

func TestFetchAllZeroCommentThreadIsComplete(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="0"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"></shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/zero/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if !got.Completeness.Complete || got.Completeness.StopReason != "exhausted_across_sorts" || got.Completeness.FetchedUnique != 0 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchAllDoesNotCallPartialSortComplete(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1">` + commentsHTML("one")
			if r.URL.Query().Get("sort") == "confidence" {
				fragment += `<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial>`
			}
			io.WriteString(w, fragment+`</shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/partial/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 0}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if got.Completeness.Complete || got.Completeness.StopReason != "max_requests_across_sorts" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchAllOperationalFailureTakesPrecedenceOverObjectBound(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			http.Error(w, "temporary", http.StatusServiceUnavailable)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if r.URL.Query().Get("sort") == "confidence" {
				io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="bounded"></faceplate-partial></shreddit-comment-tree>`)
				return
			}
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=NEW&amp;startingDepth=0"><input name="cursor" value="transient"></faceplate-partial></shreddit-comment-tree>`)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/precedence/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 1, MaxRequests: 1}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Completeness.StopReason != "expansion_transient_across_sorts" || got.Completeness.Complete {
		t.Fatalf("Completeness=%#v, want operational failure rather than masked object bound", got.Completeness)
	}
}

func TestFetchRejectsCommentTreeIdentityMismatches(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		fragment string
	}{
		{name: "noncanonical comment ID", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_BAD"></shreddit-comment></shreddit-comment-tree>`},
		{name: "noncanonical parent ID", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" parentid="comment_parent"></shreddit-comment></shreddit-comment-tree>`},
		{name: "mismatched parent ID", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" parentid="t1_other"></shreddit-comment></shreddit-comment-tree>`},
		{name: "mismatched tree post", fragment: `<shreddit-comment-tree post-id="t3_other" totalcomments="0"></shreddit-comment-tree>`},
		{name: "mismatched tree subreddit", fragment: `<shreddit-comment-tree permalink="/r/rust/comments/abc123/post/" totalcomments="0"></shreddit-comment-tree>`},
		{name: "mismatched comment post", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" permalink="/r/golang/comments/other/post/good/"></shreddit-comment></shreddit-comment-tree>`},
		{name: "mismatched comment subreddit", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" permalink="/r/rust/comments/abc123/post/good/"></shreddit-comment></shreddit-comment-tree>`},
		{name: "mismatched permalink comment", fragment: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" permalink="/r/golang/comments/abc123/post/other/"></shreddit-comment></shreddit-comment-tree>`},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
					w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
					io.WriteString(w, tc.fragment)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, page)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/identity/")
			if _, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence"); err == nil {
				t.Fatalf("Fetch accepted %s", tc.name)
			}
		})
	}
}

func TestFetchReportsDeadlineDuringExpansion(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			select {
			case <-r.Context().Done():
			case <-time.After(500 * time.Millisecond):
			}
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/deadline/")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	got, err := clientForHandler(Options{Timeout: time.Second, MaxRequests: 1}, handler).Fetch(ctx, ref, "confidence")
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if got.Completeness.StopReason != "deadline" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestExpansionCancellationIsPermanentRatherThanRetryableDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := expansionStopReason(ctx, ctx.Err()); got != "expansion_permanent" {
		t.Fatalf("expansionStopReason(context.Canceled)=%q, want expansion_permanent", got)
	}
}

func TestFetchKeepsTransientExpansionFailureDistinctFromUnsafeContinuation(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			http.Error(w, "temporary upstream failure", http.StatusServiceUnavailable)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/transient/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if got.Completeness.StopReason != "expansion_transient" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchAllSharesContinuationBudgetAcrossSorts(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="4"></shreddit-post>`
	var moreRequests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			moreRequests++
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4"><shreddit-comment thingid="t1_second"></shreddit-comment></shreddit-comment-tree>`)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			id := "first"
			if r.URL.Query().Get("sort") == "new" {
				id = "third"
			}
			fmt.Fprintf(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="4"><shreddit-comment thingid="t1_%s"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=%s&amp;startingDepth=0"><input name="cursor" value="%s"></faceplate-partial></shreddit-comment-tree>`, id, r.URL.Query().Get("sort"), id)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/budget/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if moreRequests != 1 || got.Completeness.MoreAttempted != 1 {
		t.Fatalf("more requests=%d completeness=%#v", moreRequests, got.Completeness)
	}
	if got.Completeness.Complete || got.Completeness.StopReason != "max_requests_across_sorts" || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchUsesContinuationDeclaredTotal(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	initial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_one"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	more := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="5"><shreddit-comment thingid="t1_two"></shreddit-comment><shreddit-comment thingid="t1_three"></shreddit-comment></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, more)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initial)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/declared_total/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if got.Completeness.DeclaredTotal != 5 || got.Completeness.FetchedUnique != 3 || got.Completeness.Complete || got.Completeness.StopReason != "declared_count_mismatch" {
		t.Fatalf("Completeness = %#v", got.Completeness)
	}
}

func TestFetchRejectsConflictingDuplicateCommentIdentityDuringExpansion(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	initial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"></shreddit-comment><shreddit-comment thingid="t1_parent"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1"><input name="cursor" value="next"></faceplate-partial></shreddit-comment></shreddit-comment-tree>`
	conflict := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one" permalink="/r/golang/comments/abc123/post/one/"></shreddit-comment></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, conflict)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initial)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/conflict/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Comments) != 2 || got.Completeness.StopReason != "expansion_schema" || got.Completeness.FailedMore != 1 || got.Completeness.MoreSucceeded != 0 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Snapshot=%#v, want original comments plus unresolved schema failure", got)
	}
}

func TestFetchAllRejectsConflictingHierarchyAcrossSorts(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if r.URL.Query().Get("sort") == "new" {
				io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_parent"><shreddit-comment thingid="t1_same"></shreddit-comment></shreddit-comment></shreddit-comment-tree>`)
				return
			}
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_same"></shreddit-comment></shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/cross_sort_conflict/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Comments) != 1 || got.Comments[0].ID != "t1_same" || got.Completeness.StopReason != "schema_failure_across_sorts" || got.Completeness.Complete {
		t.Fatalf("Snapshot=%#v, want only trusted earlier-sort data", got)
	}
}

func TestFetchKeepsSameContinuationCursorForDistinctParents(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	initial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="shared"></faceplate-partial></shreddit-comment-tree>`
	firstMore := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1"><input name="cursor" value="shared"></faceplate-partial></shreddit-comment><shreddit-comment thingid="t1_two"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1"><input name="cursor" value="shared"></faceplate-partial></shreddit-comment></shreddit-comment-tree>`
	var moreRequests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			moreRequests++
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			if moreRequests == 1 {
				io.WriteString(w, firstMore)
			} else {
				io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"></shreddit-comment-tree>`)
			}
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initial)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/shared_cursor/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 3}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if moreRequests != 3 || !got.Completeness.Complete || got.Completeness.MoreAttempted != 3 {
		t.Fatalf("moreRequests=%d Snapshot=%#v, want all parent-scoped continuations attempted", moreRequests, got)
	}
}

func TestFetchDoesNotDropRepeatedContinuationFromCompleteness(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" permalink="/r/golang/comments/abc123/repeated/" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="loop"></faceplate-partial></shreddit-comment-tree>`
	var moreRequests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			moreRequests++
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})

	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/repeated/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 5}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if moreRequests != 1 || got.Completeness.StopReason != "expansion_schema" || got.Completeness.MoreAttempted != 1 || got.Completeness.MoreSucceeded != 0 || got.Completeness.FailedMore != 1 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("moreRequests=%d Completeness=%#v, want repeated cursor retained as schema failure", moreRequests, got.Completeness)
	}
}

func TestFetchRejectsInitialCommentsAboveDeclaredTotal(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" permalink="/r/golang/comments/abc123/underdeclared/" comment-count="1"></shreddit-post>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_one"></shreddit-comment><shreddit-comment thingid="t1_two"></shreddit-comment></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/underdeclared/")
	_, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || !IsSchemaError(err) || IsRetryable(err) {
		t.Fatalf("Fetch() error=%v schema=%v retryable=%v", err, IsSchemaError(err), IsRetryable(err))
	}
}

func TestFetchRequiresAValidInitialDeclaredTotal(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang"></shreddit-post>`
	fragment := `<shreddit-comment thingid="t1_one" permalink="/r/golang/comments/abc123/post/one/"></shreddit-comment>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/unknown_total/")
	_, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || !IsSchemaError(err) || IsRetryable(err) {
		t.Fatalf("Fetch() error=%v schema=%v retryable=%v; want fail-closed schema error", err, IsSchemaError(err), IsRetryable(err))
	}
}

func TestFetchRejectsRepeatedInitialContinuations(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	more := `<faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="same"></faceplate-partial>`
	fragment := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1">` + more + more + `</shreddit-comment-tree>`
	var moreRequests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/") {
			moreRequests++
		}
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, fragment)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/repeated_initial/")
	_, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 2}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || !IsSchemaError(err) || IsRetryable(err) || moreRequests != 0 {
		t.Fatalf("Fetch() error=%v schema=%v retryable=%v moreRequests=%d", err, IsSchemaError(err), IsRetryable(err), moreRequests)
	}
}

func TestForbiddenVerificationWallIsRetryableWhenItCannotBeSolved(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<title>Please wait for verification</title><form><input name="js_challenge" value="1"></form>`)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/wall/")
	_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || !IsRetryable(err) || IsSchemaError(err) || errors.Is(err, ErrPermanent) {
		t.Fatalf("Fetch() error=%v retryable=%v schema=%v permanent=%v", err, IsRetryable(err), IsSchemaError(err), errors.Is(err, ErrPermanent))
	}
}

func TestFetchCountsMalformedContinuationAsUnresolvedSchemaFailure(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	initial := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`
	malformed := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="unknown"><shreddit-comment thingid="t1_one"></shreddit-comment></shreddit-comment-tree>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, malformed)
		case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, initial)
		default:
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
		}
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/malformed_total/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).Fetch(context.Background(), ref, "confidence")
	if err != nil {
		t.Fatal(err)
	}
	if got.Completeness.StopReason != "expansion_schema" || got.Completeness.FailedMore != 1 || got.Completeness.UnresolvedMore != 1 {
		t.Fatalf("Completeness=%#v, want unresolved schema failure", got.Completeness)
	}
}

func TestFetchAllPreservesEarlierSortWhenLaterSortFails(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="1"></shreddit-post>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/") {
			if r.URL.Query().Get("sort") == "new" {
				http.Error(w, "temporary", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
			io.WriteString(w, `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_one"></shreddit-comment></shreddit-comment-tree>`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/later_failure/")
	got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Comments) != 1 || got.Comments[0].ID != "t1_one" || got.Completeness.Complete || got.Completeness.StopReason != "transient_failure_across_sorts" {
		t.Fatalf("Snapshot = %#v", got)
	}
}

func TestFetchAllDoesNotDowngradeEarlierFailClosedStop(t *testing.T) {
	t.Parallel()
	page := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="2"></shreddit-post>`
	for _, tc := range []struct {
		name       string
		initial    string
		moreStatus int
		moreBody   string
		wantStop   string
	}{
		{
			name:     "unsafe continuation",
			initial:  `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/rust/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`,
			wantStop: "unsafe_continuation_across_sorts",
		},
		{
			name:       "continuation schema",
			initial:    `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`,
			moreStatus: http.StatusOK,
			moreBody:   `<shreddit-comment-tree post-id="t3_abc123" totalcomments="not-a-number"></shreddit-comment-tree>`,
			wantStop:   "expansion_schema_across_sorts",
		},
		{
			name:       "continuation permanent",
			initial:    `<shreddit-comment-tree post-id="t3_abc123" totalcomments="2"><shreddit-comment thingid="t1_one"></shreddit-comment><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`,
			moreStatus: http.StatusNotFound,
			moreBody:   `not found`,
			wantStop:   "expansion_permanent_across_sorts",
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/svc/shreddit/more-comments/"):
					w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
					w.WriteHeader(tc.moreStatus)
					io.WriteString(w, tc.moreBody)
				case strings.HasPrefix(r.URL.Path, "/svc/shreddit/comments/"):
					if r.URL.Query().Get("sort") == "new" {
						http.Error(w, "temporary", http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "text/vnd.reddit.partial+html")
					io.WriteString(w, tc.initial)
				default:
					w.Header().Set("Content-Type", "text/html")
					io.WriteString(w, page)
				}
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/fail_closed_precedence/")
			got, err := clientForHandler(Options{Timeout: time.Second, MaxComments: 10, MaxRequests: 1}, handler).FetchAll(context.Background(), ref, []string{"confidence", "new"})
			if err != nil {
				t.Fatal(err)
			}
			if got.Completeness.Complete || got.Completeness.StopReason != tc.wantStop {
				t.Fatalf("Completeness=%#v, want non-retryable %q", got.Completeness, tc.wantStop)
			}
		})
	}
	if got := failureAcrossSortsReason(errors.New("temporary"), nil, 1); got != "orphaned_comments_across_sorts" {
		t.Fatalf("orphan precedence = %q, want orphaned_comments_across_sorts", got)
	}
}

func TestFetchClassifiesUnresolvedChallengeAsRetryable(t *testing.T) {
	t.Parallel()
	challenge := `<!doctype html><title>Reddit - Please wait for verification</title><script>var n=(await(async e=>e+e)("abcd1234"));</script><form><input name="js_challenge" value="1"><input name="token" value="token-1"></form>`
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, challenge)
	})
	ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/challenge/")
	_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
	if err == nil || IsSchemaError(err) || !IsRetryable(err) {
		t.Fatalf("error=%v schema=%v retryable=%v", err, IsSchemaError(err), IsRetryable(err))
	}
	if strings.Contains(err.Error(), "token-1") || strings.Contains(err.Error(), "abcd1234") || strings.Contains(err.Error(), "js_challenge") {
		t.Fatalf("public error leaked challenge material: %v", err)
	}
}

func TestFetchClassifiesChangedVerificationAndLoginWallsAsRetryable(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`<!doctype html><title>Reddit - Please wait for verification</title><form action="/?js_challenge=changed"></form>`,
		`<!doctype html><form action=/login><input name='username'><input name='password'></form>`,
	} {
		body := body
		t.Run(fmt.Sprint(len(body)), func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				io.WriteString(w, body)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/access_wall/")
			_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
			if err == nil || IsSchemaError(err) || !IsRetryable(err) {
				t.Fatalf("error=%v schema=%v retryable=%v, want retryable access response", err, IsSchemaError(err), IsRetryable(err))
			}
		})
	}
}

func TestFetchClassifiesHTTPFailuresForRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status    int
		retryable bool
	}{
		{status: http.StatusNotFound, retryable: false},
		{status: http.StatusTooManyRequests, retryable: true},
		{status: http.StatusServiceUnavailable, retryable: true},
	} {
		tc := tc
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			t.Parallel()
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "upstream failure", tc.status)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/status/")
			_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
			if err == nil {
				t.Fatal("Fetch() unexpectedly succeeded")
			}
			if got := IsRetryable(err); got != tc.retryable {
				t.Fatalf("IsRetryable(%v)=%v, want %v", err, got, tc.retryable)
			}
		})
	}
}

func TestFetchClassifiesContentTypeAndIdentityFailuresAsSchemaDrift(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "content type", contentType: "text/plain", body: `<shreddit-post id="t3_abc123" subreddit-name="golang"></shreddit-post>`},
		{name: "identity", contentType: "text/html", body: `<shreddit-post id="t3_other" subreddit-name="golang"></shreddit-post>`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				io.WriteString(w, tc.body)
			})
			ref, _ := redditurl.Parse("https://www.reddit.com/r/golang/comments/abc123/schema/")
			_, err := clientForHandler(Options{Timeout: time.Second}, handler).Fetch(context.Background(), ref, "confidence")
			if err == nil || !IsSchemaError(err) || IsRetryable(err) {
				t.Fatalf("error=%v schema=%v retryable=%v", err, IsSchemaError(err), IsRetryable(err))
			}
		})
	}
}

func commentsHTML(ids ...string) string {
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, `<shreddit-comment thingid="t1_%s" author="agent"><div slot="comment">%s</div></shreddit-comment>`, id, id)
	}
	return b.String()
}

func TestResolveUsesConfiguredBaseWithoutLeakingOriginalQuery(t *testing.T) {
	t.Parallel()
	base, _ := url.Parse("https://example.test/root")
	got := resolve(base, "/svc/shreddit/comments/r/go/abc?sort=top")
	if got != "https://example.test/svc/shreddit/comments/r/go/abc?sort=top" {
		t.Fatalf("resolve() = %q", got)
	}
}

func mustFixture(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(fmt.Errorf("read fixture: %w", err))
	}
	return string(b)
}
