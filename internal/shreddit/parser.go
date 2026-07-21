package shreddit

import (
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/prrcarvalho/reddit-agent/internal/model"
	"github.com/prrcarvalho/reddit-agent/internal/redditurl"
	"golang.org/x/net/html"
)

var (
	commentFullname = regexp.MustCompile(`^t1_[a-z0-9]+$`)
	threadFullname  = regexp.MustCompile(`^t3_[a-z0-9]+$`)
)

func ParsePage(r io.Reader, baseURL string) (model.ParseResult, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return model.ParseResult{}, fmt.Errorf("parse HTML: %w", err)
	}
	postNode := findFirst(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "shreddit-post" })
	if postNode == nil {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit page: shreddit-post not found")
	}
	post := parsePost(postNode, baseURL)
	if !threadFullname.MatchString(post.ID) {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit page: invalid post ID %q", post.ID)
	}
	postTotal, postTotalKnown, err := nonNegativeCount(postNode, "comment-count")
	if err != nil {
		return model.ParseResult{}, err
	}
	post.CommentCount = postTotal
	if _, err := validateExposedIdentity(postNode, post.ID, post.Subreddit, "", baseURL); err != nil {
		return model.ParseResult{}, err
	}
	result := model.ParseResult{Post: post, DeclaredTotal: post.CommentCount, DeclaredTotalKnown: postTotalKnown}
	trees := findAll(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "shreddit-comment-tree" })
	if len(trees) > 1 {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit page: multiple comment trees")
	}
	var tree *html.Node
	if len(trees) == 1 {
		tree = trees[0]
	}
	if tree == nil {
		return result, nil
	}
	identityEvidence := false
	total, totalKnown, err := nonNegativeCount(tree, "totalcomments")
	if err != nil || !totalKnown && !postTotalKnown {
		return model.ParseResult{}, fmt.Errorf("invalid Shreddit comment total")
	}
	rootParentID := post.ID
	rootDepth := 0
	if !totalKnown {
		total = postTotal
		root := findFirst(tree, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "shreddit-comment" })
		if root != nil {
			parentID, hasParent := attrPresent(root, "parentid")
			rawDepth, hasDepth := attrPresent(root, "depth")
			if hasParent || hasDepth {
				if hasParent != hasDepth || !commentFullname.MatchString(parentID) {
					return model.ParseResult{}, fmt.Errorf("invalid focused Shreddit root")
				}
				depth, err := strconv.Atoi(rawDepth)
				if err != nil || depth < 0 {
					return model.ParseResult{}, fmt.Errorf("invalid focused Shreddit root")
				}
				rootParentID = parentID
				rootDepth = depth
			}
		}
	}
	if total > result.DeclaredTotal {
		result.DeclaredTotal = total
	}
	result.DeclaredTotalKnown = true
	if exposed, err := validateExposedIdentity(tree, post.ID, post.Subreddit, "", baseURL); err != nil {
		return model.ParseResult{}, err
	} else if exposed {
		identityEvidence = true
	}
	if err := walkTree(tree, post.ID, rootParentID, rootDepth, baseURL, post.Subreddit, &identityEvidence, &result); err != nil {
		return model.ParseResult{}, err
	}
	return result, nil
}

func ParseFragment(r io.Reader, threadID, parentID string, rootDepth int, baseURL string) (model.ParseResult, error) {
	return ParseFragmentFor(r, threadID, "", parentID, rootDepth, baseURL)
}

// ParseFragmentFor validates every identity exposed by a Shreddit fragment.
func ParseFragmentFor(r io.Reader, threadID, subreddit, parentID string, rootDepth int, baseURL string) (model.ParseResult, error) {
	if !threadFullname.MatchString(threadID) || (!threadFullname.MatchString(parentID) && !commentFullname.MatchString(parentID)) {
		return model.ParseResult{}, fmt.Errorf("invalid requested thread or parent fullname")
	}
	doc, err := html.Parse(r)
	if err != nil {
		return model.ParseResult{}, fmt.Errorf("parse HTML fragment: %w", err)
	}
	result := model.ParseResult{}
	identityEvidence := false
	trees := findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "shreddit-comment-tree"
	})
	if len(trees) > 1 {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit fragment: multiple comment trees")
	}
	var tree *html.Node
	if len(trees) == 1 {
		tree = trees[0]
	}
	if tree != nil {
		var err error
		result.DeclaredTotal, result.DeclaredTotalKnown, err = nonNegativeCount(tree, "totalcomments")
		if err != nil || !result.DeclaredTotalKnown {
			return model.ParseResult{}, fmt.Errorf("invalid Shreddit comment total")
		}
		if exposed, err := validateExposedIdentity(tree, threadID, subreddit, "", baseURL); err != nil {
			return model.ParseResult{}, err
		} else if exposed {
			identityEvidence = true
		}
	}
	if err := walkTree(doc, threadID, parentID, rootDepth, baseURL, subreddit, &identityEvidence, &result); err != nil {
		return model.ParseResult{}, err
	}
	if tree == nil && len(result.Comments) == 0 && len(result.Placeholders) == 0 {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit fragment: no recognized Shreddit content")
	}
	if !identityEvidence && (len(result.Comments) > 0 || len(result.Placeholders) > 0) {
		return model.ParseResult{}, fmt.Errorf("unsupported Reddit fragment: no positive requested-thread identity")
	}
	return result, nil
}

func parsePost(n *html.Node, baseURL string) model.Post {
	p := model.Post{
		ID:        attr(n, "id"),
		Subreddit: attr(n, "subreddit-name"),
		Title:     attr(n, "post-title"),
		Author:    attr(n, "author"),
		Permalink: absoluteURL(baseURL, attr(n, "permalink")),
	}
	p.Score = parseIntPtr(attr(n, "score"))
	p.CreatedAt = parseTimePtr(attr(n, "created-timestamp"))
	body := findFirstSkipping(n, func(x *html.Node) bool {
		return x.Type == html.ElementNode && (attr(x, "property") == "schema:articleBody" || strings.HasSuffix(attr(x, "id"), "-post-rtjson-content"))
	}, "shreddit-comment")
	if body != nil {
		p.Body = nodeText(body)
	}
	return p
}

func nonNegativeCount(n *html.Node, key string) (int, bool, error) {
	raw, present := attrPresent(n, key)
	if !present {
		return 0, false, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, false, fmt.Errorf("invalid %s", key)
	}
	return value, true, nil
}

func walkTree(root *html.Node, threadID, parentID string, depth int, baseURL, subreddit string, identityEvidence *bool, result *model.ParseResult) error {
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != html.ElementNode {
			if err := walkTree(child, threadID, parentID, depth, baseURL, subreddit, identityEvidence, result); err != nil {
				return err
			}
			continue
		}
		switch child.Data {
		case "shreddit-comment":
			comment := parseComment(child, threadID, parentID, depth, baseURL, len(result.Comments))
			if !commentFullname.MatchString(comment.ID) {
				return fmt.Errorf("invalid comment fullname %q", comment.ID)
			}
			if rawDepth, present := attrPresent(child, "depth"); present {
				exposedDepth, err := strconv.Atoi(rawDepth)
				if err != nil || exposedDepth != depth {
					return fmt.Errorf("comment %s exposes mismatched depth", comment.ID)
				}
			}
			if exposedParent := attr(child, "parentid"); exposedParent != "" {
				if (!threadFullname.MatchString(exposedParent) && !commentFullname.MatchString(exposedParent)) || exposedParent != parentID {
					return fmt.Errorf("comment %s exposes mismatched parent %q", comment.ID, exposedParent)
				}
				if exposedParent == threadID {
					*identityEvidence = true
				}
			}
			if exposed, err := validateExposedIdentity(child, threadID, subreddit, comment.ID, baseURL); err != nil {
				return err
			} else if exposed {
				*identityEvidence = true
			}
			result.Comments = append(result.Comments, comment)
			result.Traversal = append(result.Traversal, model.TraversalItem{Comment: &comment})
			if err := walkTree(child, threadID, comment.ID, depth+1, baseURL, subreddit, identityEvidence, result); err != nil {
				return err
			}
		case "faceplate-partial":
			if hasClass(child, "more-comments-partial") {
				cursorNodes := findAllSkipping(child, func(x *html.Node) bool {
					return x.Type == html.ElementNode && x.Data == "input" && attr(x, "name") == "cursor"
				}, "shreddit-comment")
				if len(cursorNodes) != 1 {
					return fmt.Errorf("malformed more-comments element: exactly one cursor is required")
				}
				cursor := attr(cursorNodes[0], "value")
				path := attr(child, "src")
				if path == "" || cursor == "" {
					return fmt.Errorf("malformed more-comments element: src and cursor are required")
				}
				placeholder := model.Placeholder{ParentID: parentID, Path: path, Cursor: cursor, Depth: depth, Order: len(result.Placeholders)}
				result.Placeholders = append(result.Placeholders, placeholder)
				result.Traversal = append(result.Traversal, model.TraversalItem{Placeholder: &placeholder})
			}
		default:
			if err := walkTree(child, threadID, parentID, depth, baseURL, subreddit, identityEvidence, result); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateExposedIdentity(n *html.Node, threadID, subreddit, commentID, baseURL string) (bool, error) {
	evidence := false
	if exposed := attr(n, "subreddit-name"); exposed != "" && subreddit != "" && !strings.EqualFold(exposed, subreddit) {
		return false, fmt.Errorf("Shreddit markup exposes a mismatched subreddit")
	}
	for _, key := range []string{"post-id", "postid"} {
		if exposed := attr(n, key); exposed != "" {
			if !threadFullname.MatchString(exposed) || exposed != threadID {
				return false, fmt.Errorf("Shreddit markup exposes mismatched post ID %q", exposed)
			}
			evidence = true
		}
	}
	raw := attr(n, "permalink")
	if raw == "" {
		return evidence, nil
	}
	u, err := approvedPermalink(baseURL, raw)
	if err != nil {
		return false, err
	}
	identity, err := redditurl.Parse(u.String())
	if err != nil || identity.ThreadID != threadID || (subreddit != "" && !strings.EqualFold(identity.Subreddit, subreddit)) {
		return false, fmt.Errorf("Shreddit markup exposes a permalink for another thread")
	}
	if commentID != "" {
		if identity.FocusCommentID != commentID {
			return false, fmt.Errorf("comment %s exposes a mismatched permalink", commentID)
		}
	} else if identity.FocusCommentID != "" {
		return false, fmt.Errorf("post or tree exposes a comment permalink")
	}
	return true, nil
}

func approvedPermalink(baseURL, raw string) (*url.URL, error) {
	ref, err := url.Parse(raw)
	if err != nil || ref.Opaque != "" || ref.RawQuery != "" || ref.ForceQuery || ref.Fragment != "" {
		return nil, fmt.Errorf("invalid exposed permalink")
	}
	if ref.IsAbs() && (ref.Scheme != "https" || ref.User != nil || ref.Port() != "" || !approvedRedditHost(ref.Hostname())) {
		return nil, fmt.Errorf("absolute exposed permalink is not an approved Reddit HTTPS origin")
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid permalink base")
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != "https" || resolved.User != nil || resolved.Port() != "" || !approvedRedditHost(resolved.Hostname()) {
		return nil, fmt.Errorf("exposed permalink is not an approved Reddit HTTPS origin")
	}
	return resolved, nil
}

func approvedRedditHost(host string) bool {
	switch strings.ToLower(host) {
	case "reddit.com", "www.reddit.com", "old.reddit.com":
		return true
	default:
		return false
	}
}

func parseComment(n *html.Node, threadID, parentID string, depth int, baseURL string, order int) model.Comment {
	c := model.Comment{
		ID:        attr(n, "thingid"),
		ThreadID:  threadID,
		ParentID:  parentID,
		Depth:     depth,
		Author:    attr(n, "author"),
		Score:     parseIntPtr(attr(n, "score")),
		CreatedAt: parseTimePtr(attr(n, "created")),
		Permalink: absoluteURL(baseURL, attr(n, "permalink")),
		Order:     order,
	}
	body := findFirstSkipping(n, func(x *html.Node) bool {
		return x.Type == html.ElementNode && attr(x, "slot") == "comment"
	}, "shreddit-comment")
	if body != nil {
		c.Body = nodeText(body)
	}
	return c
}

func attr(n *html.Node, key string) string {
	value, _ := attrPresent(n, key)
	return value
}

func attrPresent(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val, true
		}
	}
	return "", false
}

func findFirst(n *html.Node, match func(*html.Node) bool) *html.Node {
	if match(n) {
		return n
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if got := findFirst(child, match); got != nil {
			return got
		}
	}
	return nil
}

func findAll(n *html.Node, match func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(current *html.Node) {
		if match(current) {
			out = append(out, current)
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return out
}

func findFirstSkipping(n *html.Node, match func(*html.Node) bool, skipTag string) *html.Node {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == skipTag {
			continue
		}
		if match(child) {
			return child
		}
		if got := findFirstSkipping(child, match, skipTag); got != nil {
			return got
		}
	}
	return nil
}

func findAllSkipping(n *html.Node, match func(*html.Node) bool, skipTag string) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(current *html.Node) {
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			if child.Type == html.ElementNode && child.Data == skipTag {
				continue
			}
			if match(child) {
				out = append(out, child)
			}
			walk(child)
		}
	}
	walk(n)
	return out
}

func hasClass(n *html.Node, want string) bool {
	for _, class := range strings.Fields(attr(n, "class")) {
		if class == want {
			return true
		}
	}
	return false
}

func absoluteURL(baseURL, raw string) string {
	if raw == "" {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return raw
	}
	return base.ResolveReference(ref).String()
}

func parseIntPtr(raw string) *int {
	if raw == "" {
		return nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil
	}
	return &v
}

func parseTimePtr(raw string) *time.Time {
	if raw == "" {
		return nil
	}
	layouts := []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999-0700", "2006-01-02T15:04:05-0700"}
	for _, layout := range layouts {
		if v, err := time.Parse(layout, raw); err == nil {
			v = v.UTC()
			return &v
		}
	}
	return nil
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		if cur.Type == html.ElementNode && cur.Data == "br" {
			b.WriteByte('\n')
			return
		}
		block := cur.Type == html.ElementNode && isBlock(cur.Data)
		if block && b.Len() > 0 {
			b.WriteString("\n\n")
		}
		for child := cur.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
		if block {
			b.WriteString("\n\n")
		}
	}
	walk(n)
	return normalizeText(b.String())
}

func isBlock(tag string) bool {
	switch tag {
	case "p", "li", "blockquote", "pre", "h1", "h2", "h3", "h4", "h5", "h6":
		return true
	default:
		return false
	}
}

func normalizeText(raw string) string {
	raw = strings.ReplaceAll(raw, "\r", "")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.Join(strings.FieldsFunc(line, unicode.IsSpace), " ")
		if line == "" {
			if len(out) > 0 && !blank {
				out = append(out, "")
				blank = true
			}
			continue
		}
		out = append(out, line)
		blank = false
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}
