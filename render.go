package main

// Compact markdown renderers, a port of render.py from ekatiyar/simple-reddit-mcp.
// An archived post has over a hundred fields; these keep the few that matter and
// stay inside a character budget, counted in characters as in the original.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultMaxChars = 40000
	bodyMaxChars    = 1500
	indent          = "  "

	// Younger posts on Arctic Shift have placeholder score and num_comments.
	backfill = 36 * time.Hour

	freshnessNote = "_Posted under 36h ago: Arctic Shift has not backfilled `score` / " +
		"`num_comments` yet, so those numbers are placeholders, not real vote counts._"
)

// thing is a post, comment or subreddit as the archives send it.
type thing = map[string]any

func str(t thing, key string) string {
	s, _ := t[key].(string)
	return s
}

// num reads a number however it was sent: created_utc arrives as an int, a float or a string.
func num(v any) (float64, bool) {
	switch v := v.(type) {
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	}
	return 0, false
}

func intOf(t thing, key string) int64 {
	f, _ := num(t[key])
	return int64(f)
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

type renderer struct {
	now   func() time.Time
	fresh bool // whether the source backfills scores late, so new posts need a warning
}

func (r renderer) age(created any) string {
	c, ok := num(created)
	if !ok {
		return "unknown age"
	}
	seconds := float64(r.now().Unix()) - c
	if seconds < 0 {
		return "just now"
	}
	for _, u := range []struct {
		size float64
		name string
	}{{31557600, "y"}, {2629800, "mo"}, {604800, "w"}, {86400, "d"}, {3600, "h"}, {60, "m"}} {
		if seconds >= u.size {
			return fmt.Sprintf("%d%s ago", int64(seconds/u.size), u.name)
		}
	}
	return fmt.Sprintf("%ds ago", int64(seconds))
}

// when is the age and the date, since this server is mostly used for old posts.
func (r renderer) when(created any) string {
	c, ok := num(created)
	if !ok {
		return r.age(created)
	}
	return r.age(created) + " (" + time.Unix(int64(c), 0).UTC().Format(time.DateOnly) + ")"
}

func author(t thing) string {
	a := str(t, "author")
	if a == "" || a == "[deleted]" || a == "[removed]" {
		return "u/[deleted]"
	}
	return "u/" + a
}

// cut returns the first n characters of s.
func cut(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

func clip(s string, limit int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strings.TrimRight(cut(s, limit), " \n\t") + " ... [body truncated]"
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimRight(line, "\r")
}

func permalink(t thing) string {
	p := str(t, "permalink")
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	return "https://www.reddit.com" + p
}

func (r renderer) isFresh(t thing) bool {
	c, ok := num(t["created_utc"])
	return r.fresh && ok && float64(r.now().Unix())-c < backfill.Seconds()
}

func (r renderer) postHeader(p thing) []string {
	lines := []string{"# " + or(str(p, "title"), "(no title)"), ""}
	lines = append(lines, strings.Join([]string{
		"r/" + or(str(p, "subreddit"), "?"),
		author(p),
		fmt.Sprintf("%d points", intOf(p, "score")),
		fmt.Sprintf("%d comments", intOf(p, "num_comments")),
		r.when(p["created_utc"]),
	}, " | "))
	if link := permalink(p); link != "" {
		lines = append(lines, link)
	}
	if link := str(p, "url"); link != "" && !strings.HasPrefix(link, "https://www.reddit.com") {
		lines = append(lines, "Link: "+link)
	}
	if r.isFresh(p) {
		lines = append(lines, "", freshnessNote)
	}
	if body := clip(str(p, "selftext"), bodyMaxChars); body != "" {
		lines = append(lines, "", body)
	}
	return lines
}

// Comment trees have Arctic Shift's shape, {"kind": "t1"|"more", "data": {...}},
// and the trees built from PullPush's flat lists use it too.

func children(data thing) []any {
	replies, _ := data["replies"].(thing)
	inner, _ := replies["data"].(thing)
	list, _ := inner["children"].([]any)
	return list
}

func ordered(nodes []any, sortTop bool) []any {
	if !sortTop {
		return nodes
	}
	key := func(n any) (int, int64) {
		node, _ := n.(thing)
		if str(node, "kind") == "more" {
			return 1, 0
		}
		data, _ := node["data"].(thing)
		return 0, -intOf(data, "score")
	}
	out := slices.Clone(nodes)
	slices.SortStableFunc(out, func(a, b any) int {
		am, as := key(a)
		bm, bs := key(b)
		if am != bm {
			return am - bm
		}
		return int(max(-1, min(1, as-bs)))
	})
	return out
}

func (r renderer) commentLines(n any, depth int, out *[]string) {
	node, _ := n.(thing)
	data, _ := node["data"].(thing)
	pad := strings.Repeat(indent, depth)
	switch str(node, "kind") {
	case "more":
		count := intOf(data, "count")
		if count == 0 {
			ids, _ := data["children"].([]any)
			count = int64(len(ids))
		}
		*out = append(*out, fmt.Sprintf("%s- _[+%d more replies]_", pad, count))
	case "t1":
		body := strings.ReplaceAll(clip(str(data, "body"), bodyMaxChars), "\n", "\n"+pad+indent)
		header := fmt.Sprintf("%s (%d pts, %s)", author(data), intOf(data, "score"), r.age(data["created_utc"]))
		*out = append(*out, fmt.Sprintf("%s- **%s**: %s", pad, header, body))
		for _, child := range ordered(children(data), false) {
			r.commentLines(child, depth+1, out)
		}
	}
}

// document is a rendered answer. The head (the source, and anything that must
// not be lost) is kept whole, and the body is cut to fit the budget.
func document(head []string, body []string, maxChars int, narrow string) string {
	top := strings.Join(head, "\n")
	if top != "" {
		top += "\n\n"
	}
	text := top + strings.Join(body, "\n")
	if utf8.RuneCountInString(text) <= maxChars {
		return text
	}
	notice := fmt.Sprintf("\n\n_[output truncated at %d characters - narrow with `%s` or raise `max_chars`]_", maxChars, narrow)
	keep := max(0, maxChars-utf8.RuneCountInString(notice))
	// The source line survives even a tiny budget.
	if len(head) > 0 {
		keep = max(keep, utf8.RuneCountInString(head[0]))
	}
	return strings.TrimRight(cut(text, keep), " \n\t") + notice
}

func (r renderer) thread(post thing, tree []any, sortTop bool) []string {
	var lines []string
	if post != nil {
		lines = append(r.postHeader(post), "", "---", "")
	}
	if len(tree) == 0 {
		if post != nil {
			lines = append(lines, "_No comments._")
		} else {
			lines = append(lines, "No comments found.")
		}
	}
	for _, node := range ordered(tree, sortTop) {
		r.commentLines(node, 0, &lines)
	}
	return lines
}

func (r renderer) posts(posts []thing) []string {
	if len(posts) == 0 {
		return []string{"No posts matched."}
	}
	lines := []string{fmt.Sprintf("%d post(s):", len(posts)), ""}
	fresh := false
	for _, p := range posts {
		fresh = fresh || r.isFresh(p)
		lines = append(lines, fmt.Sprintf("- **%s** (`%s`) - r/%s | %s | %d points | %d comments | %s",
			or(str(p, "title"), "(no title)"), or(str(p, "id"), "?"), or(str(p, "subreddit"), "?"),
			author(p), intOf(p, "score"), intOf(p, "num_comments"), r.when(p["created_utc"])))
		if link := permalink(p); link != "" {
			lines = append(lines, indent+link)
		}
		if body := clip(str(p, "selftext"), 300); body != "" {
			lines = append(lines, indent+firstLine(body))
		}
	}
	if fresh {
		lines = append(lines, "", freshnessNote)
	}
	return lines
}

func (r renderer) comments(comments []thing) []string {
	if len(comments) == 0 {
		return []string{"No comments matched."}
	}
	lines := []string{fmt.Sprintf("%d comment(s):", len(comments)), ""}
	for _, c := range comments {
		lines = append(lines, fmt.Sprintf("- **%s** in r/%s (%d pts, %s, `%s` under `%s`)",
			author(c), or(str(c, "subreddit"), "?"), intOf(c, "score"), r.when(c["created_utc"]),
			or(str(c, "id"), "?"), or(str(c, "link_id"), "?")))
		lines = append(lines, strings.ReplaceAll(indent+clip(str(c, "body"), bodyMaxChars), "\n", "\n"+indent))
	}
	return lines
}

func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func (r renderer) subreddits(subs []thing) []string {
	if len(subs) == 0 {
		return []string{"No subreddits matched."}
	}
	lines := []string{fmt.Sprintf("%d subreddit(s):", len(subs)), ""}
	for _, s := range subs {
		nsfw := ""
		if b, _ := s["over18"].(bool); b {
			nsfw = " [NSFW]"
		}
		lines = append(lines, fmt.Sprintf("- **r/%s**%s - %s subscribers | created %s",
			or(str(s, "display_name"), "?"), nsfw, thousands(intOf(s, "subscribers")), r.age(s["created_utc"])))
		if d := clip(str(s, "public_description"), 200); d != "" {
			lines = append(lines, indent+firstLine(d))
		}
	}
	return lines
}

// renderRaw is the archive's JSON, wrapped to name the source.
func renderRaw(source string, notes []string, data any, maxChars int) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	payload := struct {
		Source string   `json:"source"`
		Notes  []string `json:"notes,omitempty"`
		Data   any      `json:"data"`
	}{source, notes, data}
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	text := strings.TrimRight(b.String(), "\n")
	if utf8.RuneCountInString(text) <= maxChars {
		return text, nil
	}
	notice := fmt.Sprintf("\n... [raw output truncated at %d characters; this JSON is incomplete]", maxChars)
	// The first lines name the source, so they always stay.
	return cut(text, max(64, maxChars-utf8.RuneCountInString(notice))) + notice, nil
}
