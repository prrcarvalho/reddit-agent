package shreddit

import (
	"os"
	"strings"
	"testing"
)

func TestParsePageReconstructsPostAndCommentTree(t *testing.T) {
	t.Parallel()
	f, err := os.Open("testdata/thread.html")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	got, err := ParsePage(f, "https://www.reddit.com")
	if err != nil {
		t.Fatalf("ParsePage() error = %v", err)
	}
	if got.Post.ID != "t3_abc123" || got.Post.Title != "A useful thread" {
		t.Fatalf("Post = %#v", got.Post)
	}
	if got.Post.Body != "First paragraph.\n\nSecond paragraph with emphasis." {
		t.Fatalf("Post.Body = %q", got.Post.Body)
	}
	if got.DeclaredTotal != 4 {
		t.Fatalf("DeclaredTotal = %d", got.DeclaredTotal)
	}
	if len(got.Comments) != 2 {
		t.Fatalf("len(Comments) = %d", len(got.Comments))
	}
	if got.Comments[0].ID != "t1_parent" || got.Comments[0].ParentID != "t3_abc123" || got.Comments[0].Depth != 0 {
		t.Fatalf("parent comment = %#v", got.Comments[0])
	}
	if got.Comments[1].ID != "t1_child" || got.Comments[1].ParentID != "t1_parent" || got.Comments[1].Depth != 1 {
		t.Fatalf("child comment = %#v", got.Comments[1])
	}
	if got.Comments[1].Body != "Nested reply." {
		t.Fatalf("child body = %q", got.Comments[1].Body)
	}
	if len(got.Placeholders) != 1 {
		t.Fatalf("len(Placeholders) = %d", len(got.Placeholders))
	}
	if p := got.Placeholders[0]; p.ParentID != "t1_parent" || p.Cursor != "cursor-one" || p.Depth != 1 || !strings.Contains(p.Path, "/more-comments/") {
		t.Fatalf("placeholder = %#v", p)
	}
	if len(got.Traversal) != 3 || got.Traversal[0].Comment == nil || got.Traversal[0].Comment.ID != "t1_parent" || got.Traversal[1].Comment == nil || got.Traversal[1].Comment.ID != "t1_child" || got.Traversal[2].Placeholder == nil || got.Traversal[2].Placeholder.ParentID != "t1_parent" {
		t.Fatalf("Traversal = %#v, want parent, child, then inline continuation", got.Traversal)
	}
}

func TestParsePageUsesPostTotalWhenFocusedTreeOmitsTotal(t *testing.T) {
	t.Parallel()
	body := `<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="6">` +
		`<shreddit-comment-tree post-id="t3_abc123">` +
		`<shreddit-comment thingid="t1_parent" parentid="t1_ancestor" depth="4"><shreddit-comment thingid="t1_reply" parentid="t1_parent" depth="5"></shreddit-comment></shreddit-comment>` +
		`</shreddit-comment-tree></shreddit-post>`
	got, err := ParsePage(strings.NewReader(body), "https://www.reddit.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.DeclaredTotal != 6 || !got.DeclaredTotalKnown || len(got.Comments) != 2 || got.Comments[0].ParentID != "t1_ancestor" || got.Comments[0].Depth != 4 || got.Comments[1].ParentID != "t1_parent" || got.Comments[1].Depth != 5 {
		t.Fatalf("ParsePage()=%#v", got)
	}
}

func TestParseFragmentAttachesRootToPlaceholderParent(t *testing.T) {
	t.Parallel()
	f, err := os.Open("testdata/more.html")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	got, err := ParseFragment(f, "t3_abc123", "t1_parent", 1, "https://www.reddit.com")
	if err != nil {
		t.Fatalf("ParseFragment() error = %v", err)
	}
	if len(got.Comments) != 2 {
		t.Fatalf("len(Comments) = %d", len(got.Comments))
	}
	if got.Comments[0].ParentID != "t1_parent" || got.Comments[0].Depth != 1 {
		t.Fatalf("root expanded comment = %#v", got.Comments[0])
	}
	if got.Comments[1].ParentID != got.Comments[0].ID || got.Comments[1].Depth != 2 {
		t.Fatalf("nested expanded comment = %#v", got.Comments[1])
	}
}

func TestParseFragmentRejectsUnrecognizedHTML(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`<!doctype html><html><body>not a Shreddit fragment</body></html>`,
		`<form action="/login"><input name="username"></form>`,
		``,
	} {
		if _, err := ParseFragment(strings.NewReader(body), "t3_abc123", "t3_abc123", 0, "https://www.reddit.com"); err == nil {
			t.Fatalf("ParseFragment(%q) accepted unrecognized HTML", body)
		}
	}
}

func TestParseFragmentAcceptsRecognizedZeroCommentTree(t *testing.T) {
	t.Parallel()
	got, err := ParseFragment(strings.NewReader(`<shreddit-comment-tree totalcomments="0"></shreddit-comment-tree>`), "t3_abc123", "t3_abc123", 0, "https://www.reddit.com")
	if err != nil {
		t.Fatalf("ParseFragment() error = %v", err)
	}
	if got.DeclaredTotal != 0 || len(got.Comments) != 0 || len(got.Placeholders) != 0 {
		t.Fatalf("ParseFragment() = %#v", got)
	}
}

func TestParseRejectsMalformedDeclaredTotals(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`<shreddit-comment-tree post-id="t3_abc123"></shreddit-comment-tree>`,
		`<shreddit-comment-tree post-id="t3_abc123" totalcomments="unknown"></shreddit-comment-tree>`,
		`<shreddit-comment-tree post-id="t3_abc123" totalcomments="-1"></shreddit-comment-tree>`,
	} {
		if _, err := ParseFragmentFor(strings.NewReader(body), "t3_abc123", "golang", "t3_abc123", 0, "https://www.reddit.com"); err == nil {
			t.Fatalf("ParseFragmentFor accepted malformed declared total in %q", body)
		}
	}
	for _, body := range []string{
		`<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="unknown"></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="-1"></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="golang" comment-count="0"></shreddit-post><shreddit-comment-tree totalcomments="unknown"></shreddit-comment-tree>`,
	} {
		if _, err := ParsePage(strings.NewReader(body), "https://www.reddit.com"); err == nil {
			t.Fatalf("ParsePage accepted malformed declared total in %q", body)
		}
	}
}

func TestParseRejectsNoncanonicalCommentAndParentIDs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     string
		parentID string
	}{
		{name: "uppercase comment", body: `<shreddit-comment-tree><shreddit-comment thingid="t1_BAD"></shreddit-comment></shreddit-comment-tree>`, parentID: "t3_abc123"},
		{name: "wrong comment kind", body: `<shreddit-comment-tree><shreddit-comment thingid="t2_bad"></shreddit-comment></shreddit-comment-tree>`, parentID: "t3_abc123"},
		{name: "punctuated comment", body: `<shreddit-comment-tree><shreddit-comment thingid="t1_bad-id"></shreddit-comment></shreddit-comment-tree>`, parentID: "t3_abc123"},
		{name: "bad supplied parent", body: `<shreddit-comment-tree totalcomments="0"></shreddit-comment-tree>`, parentID: "comment_parent"},
		{name: "bad exposed parent", body: `<shreddit-comment-tree><shreddit-comment thingid="t1_good" parentid="comment_parent"></shreddit-comment></shreddit-comment-tree>`, parentID: "t3_abc123"},
		{name: "mismatched exposed parent", body: `<shreddit-comment-tree><shreddit-comment thingid="t1_good" parentid="t1_other"></shreddit-comment></shreddit-comment-tree>`, parentID: "t3_abc123"},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseFragment(strings.NewReader(tc.body), "t3_abc123", tc.parentID, 0, "https://www.reddit.com"); err == nil {
				t.Fatalf("ParseFragment accepted %s", tc.name)
			}
		})
	}
}

func TestParseFragmentRejectsUnprovenIdentityAndMalformedContinuations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "non-empty fragment without identity evidence", body: `<shreddit-comment-tree totalcomments="1"><shreddit-comment thingid="t1_good"></shreddit-comment></shreddit-comment-tree>`},
		{name: "more marker missing both fields", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial"></faceplate-partial></shreddit-comment-tree>`},
		{name: "more marker missing cursor", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=1"></faceplate-partial></shreddit-comment-tree>`},
		{name: "more marker missing source", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial"><input name="cursor" value="next"></faceplate-partial></shreddit-comment-tree>`},
		{name: "more marker has ambiguous cursors", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><faceplate-partial class="more-comments-partial" src="/svc/shreddit/more-comments/golang/t3_abc123?sort=CONFIDENCE&amp;startingDepth=0"><input name="cursor" value="one"><input name="cursor" value="two"></faceplate-partial></shreddit-comment-tree>`},
		{name: "multiple comment trees", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"></shreddit-comment-tree><shreddit-comment-tree><shreddit-comment thingid="t1_good"></shreddit-comment></shreddit-comment-tree>`},
		{name: "mismatched exposed subreddit", body: `<shreddit-comment-tree post-id="t3_abc123" subreddit-name="rust" totalcomments="0"></shreddit-comment-tree>`},
		{name: "mismatched exposed depth", body: `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" depth="7"></shreddit-comment></shreddit-comment-tree>`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseFragmentFor(strings.NewReader(tc.body), "t3_abc123", "golang", "t3_abc123", 0, "https://www.reddit.com"); err == nil {
				t.Fatalf("ParseFragmentFor accepted %s", tc.name)
			}
		})
	}
}

func TestParseFragmentMatchesContinuationClassAsAToken(t *testing.T) {
	t.Parallel()
	body := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="0"><faceplate-partial class="not-more-comments-partial" src="https://evil.example/"></faceplate-partial></shreddit-comment-tree>`
	got, err := ParseFragmentFor(strings.NewReader(body), "t3_abc123", "golang", "t3_abc123", 0, "https://www.reddit.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Placeholders) != 0 {
		t.Fatalf("Placeholders=%#v, want similarly named class ignored", got.Placeholders)
	}
}

func TestParseRejectsOffOriginAbsolutePermalinks(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://evil.example/r/golang/comments/abc123/post/good/",
		"http://www.reddit.com/r/golang/comments/abc123/post/good/",
		"https://user@www.reddit.com/r/golang/comments/abc123/post/good/",
		"https://www.reddit.com:444/r/golang/comments/abc123/post/good/",
	} {
		body := `<shreddit-comment-tree totalcomments="1"><shreddit-comment thingid="t1_good" permalink="` + raw + `"></shreddit-comment></shreddit-comment-tree>`
		if _, err := ParseFragmentFor(strings.NewReader(body), "t3_abc123", "golang", "t3_abc123", 0, "https://www.reddit.com"); err == nil {
			t.Fatalf("ParseFragmentFor accepted permalink %q", raw)
		}
	}
}

func TestParseRejectsPermalinksWithoutExactObjectIdentity(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"/r/golang/comments/abc123/post/",
		"/r/golang/comments/abc123/post/good/extra/",
		"/r/golang/comments/abc123/post%2Fescape/good/",
		"//r/golang/comments/abc123/post/good/",
		"/r/golang/comments/abc123/post/good/?access_token=secret",
		"/r/golang/comments/abc123/post/good/#secret",
	} {
		body := `<shreddit-comment-tree post-id="t3_abc123" totalcomments="1"><shreddit-comment thingid="t1_good" permalink="` + raw + `"></shreddit-comment></shreddit-comment-tree>`
		if _, err := ParseFragmentFor(strings.NewReader(body), "t3_abc123", "golang", "t3_abc123", 0, "https://www.reddit.com"); err == nil {
			t.Fatalf("ParseFragmentFor accepted permalink without exact comment identity %q", raw)
		}
	}
}

func TestParsePageRejectsExposedPostIdentityMismatches(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`<shreddit-post id="T3_abc123" subreddit-name="golang"></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="golang"><shreddit-comment-tree post-id="t3_other"></shreddit-comment-tree></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="golang"><shreddit-comment-tree permalink="/r/rust/comments/abc123/post/"></shreddit-comment-tree></shreddit-post>`,
		`<shreddit-post id="t3_abc123" subreddit-name="golang"><shreddit-comment-tree><shreddit-comment thingid="t1_good" permalink="/r/golang/comments/other/post/good/"></shreddit-comment></shreddit-comment-tree></shreddit-post>`,
	} {
		if _, err := ParsePage(strings.NewReader(body), "https://www.reddit.com"); err == nil {
			t.Fatalf("ParsePage accepted mismatched identity in %q", body)
		}
	}
}
