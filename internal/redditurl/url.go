package redditurl

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	base36ID      = regexp.MustCompile(`^[a-z0-9]+$`)
	subredditName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

type Reference struct {
	ThreadID       string
	PostID         string
	Subreddit      string
	Slug           string
	FocusCommentID string
	CanonicalURL   string
}

func Parse(raw string) (Reference, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return Reference{}, fmt.Errorf("invalid Reddit URL")
	}
	if u.User != nil || u.Port() != "" {
		return Reference{}, fmt.Errorf("Reddit URL must not contain userinfo or a port")
	}
	host := strings.ToLower(u.Hostname())
	if host != "reddit.com" && host != "www.reddit.com" && host != "old.reddit.com" {
		return Reference{}, fmt.Errorf("unsupported host %q", u.Hostname())
	}

	parts, err := splitPath(u.EscapedPath())
	if err != nil {
		return Reference{}, err
	}
	if len(parts) < 5 || len(parts) > 6 || !strings.EqualFold(parts[0], "r") || !strings.EqualFold(parts[2], "comments") {
		return Reference{}, fmt.Errorf("expected a Reddit post permalink")
	}
	sub := parts[1]
	postID := strings.ToLower(parts[3])
	slug := parts[4]
	if !subredditName.MatchString(sub) || !base36ID.MatchString(postID) || slug == "" {
		return Reference{}, fmt.Errorf("invalid subreddit, post ID, or slug")
	}

	canonical := (&url.URL{
		Scheme: "https",
		Host:   "www.reddit.com",
		Path:   "/r/" + sub + "/comments/" + postID + "/" + slug + "/",
	}).String()
	ref := Reference{
		ThreadID:     "t3_" + postID,
		PostID:       postID,
		Subreddit:    sub,
		Slug:         slug,
		CanonicalURL: canonical,
	}
	if len(parts) == 6 {
		commentID := strings.ToLower(parts[5])
		if !base36ID.MatchString(commentID) {
			return Reference{}, fmt.Errorf("invalid comment ID")
		}
		ref.FocusCommentID = "t1_" + commentID
	}
	return ref, nil
}

func splitPath(escapedPath string) ([]string, error) {
	escapedPath = strings.TrimPrefix(escapedPath, "/")
	raw := strings.Split(escapedPath, "/")
	for len(raw) > 0 && raw[len(raw)-1] == "" {
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("expected a Reddit post permalink")
	}
	parts := make([]string, len(raw))
	for i, escaped := range raw {
		if escaped == "" {
			return nil, fmt.Errorf("invalid empty path segment")
		}
		part, err := url.PathUnescape(escaped)
		if err != nil || unsafePathSegment(part) {
			return nil, fmt.Errorf("invalid Reddit URL path segment")
		}
		parts[i] = part
	}
	return parts, nil
}

func unsafePathSegment(part string) bool {
	if part == "." || part == ".." {
		return true
	}
	for _, r := range part {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
