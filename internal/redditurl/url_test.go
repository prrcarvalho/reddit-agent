package redditurl

import (
	"strings"
	"testing"
)

func TestParsePostURL(t *testing.T) {
	t.Parallel()
	got, err := Parse("https://www.reddit.com/r/golang/comments/abc123/example_title/?utm_source=share")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got.ThreadID != "t3_abc123" || got.PostID != "abc123" || got.Subreddit != "golang" {
		t.Fatalf("Parse() = %#v", got)
	}
	if got.FocusCommentID != "" {
		t.Fatalf("FocusCommentID = %q", got.FocusCommentID)
	}
	if got.CanonicalURL != "https://www.reddit.com/r/golang/comments/abc123/example_title/" {
		t.Fatalf("CanonicalURL = %q", got.CanonicalURL)
	}
}

func TestParseCommentPermalink(t *testing.T) {
	t.Parallel()
	got, err := Parse("https://old.reddit.com/r/golang/comments/abc123/example_title/def456/")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got.FocusCommentID != "t1_def456" {
		t.Fatalf("FocusCommentID = %q", got.FocusCommentID)
	}
}

func TestParseRejectsNonRedditHost(t *testing.T) {
	t.Parallel()
	if _, err := Parse("https://example.com/r/golang/comments/abc123/title/"); err == nil {
		t.Fatal("Parse() accepted a non-Reddit host")
	}
}

func TestParseRejectsMalformedPostID(t *testing.T) {
	t.Parallel()
	if _, err := Parse("https://reddit.com/r/golang/comments/not-an-id/title/"); err == nil {
		t.Fatal("Parse() accepted malformed post ID")
	}
}

func TestParseRejectsURLAuthorityAndPathInjection(t *testing.T) {
	t.Parallel()
	tests := []string{
		"https://user@reddit.com/r/golang/comments/abc123/title/",
		"https://reddit.com:443/r/golang/comments/abc123/title/",
		"https://reddit.com/r/go%2Flang/comments/abc123/title/",
		"https://reddit.com/r/golang/comments/abc123/title%5Cescape/",
		"https://reddit.com/r/golang/comments/abc123/title%0AInjected/",
		"https://reddit.com/r/golang/comments/abc123/title%00suffix/",
		"https://reddit.com/r/golang/comments/abc123/../",
		"https://reddit.com/r/golang/comments/abc123/%2e%2e/",
	}
	for _, raw := range tests {
		raw := raw
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(raw); err == nil {
				t.Fatalf("Parse(%q) accepted an unsafe URL", raw)
			}
		})
	}
}

func TestParseBuildsEscapedCanonicalURL(t *testing.T) {
	t.Parallel()
	got, err := Parse("https://reddit.com/r/GoLang/comments/ABC123/a%20useful%20title/")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if got.PostID != "abc123" || got.Subreddit != "GoLang" {
		t.Fatalf("Parse() = %#v", got)
	}
	if got.CanonicalURL != "https://www.reddit.com/r/GoLang/comments/abc123/a%20useful%20title/" {
		t.Fatalf("CanonicalURL = %q", got.CanonicalURL)
	}
	if strings.ContainsAny(got.CanonicalURL, "\r\n") {
		t.Fatalf("CanonicalURL contains a control: %q", got.CanonicalURL)
	}
}
