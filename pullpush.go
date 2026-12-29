package main

// PullPush (https://pullpush.io/). Only the parameters its documentation lists
// are sent: it may ignore others without saying so.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	pullpushURL     = "https://api.pullpush.io"
	pullpushTimeout = 60 * time.Second // answers took 0.3 to 40s
	pageSize        = 100              // the most one request returns
	// Looking for one comment's replies means reading the thread from there on.
	focusScanPages = 20
)

type pullpush struct {
	c    *client
	base string
	now  func() time.Time
	slot chan struct{} // one request at a time
}

func newPullpush(c *client, base string) *pullpush {
	return &pullpush{c: c, base: base, now: time.Now, slot: make(chan struct{}, 1)}
}

func (p *pullpush) get(ctx context.Context, path string, q url.Values) ([]thing, error) {
	u := p.base + path + "?" + q.Encode()
	parse := func(body []byte) ([]thing, string, bool) {
		data, errText, ok := envelope(body)
		if !ok || errText != "" {
			return nil, errText, ok
		}
		items, ok := things(data)
		return items, "", ok
	}
	if body := p.c.cached(u); body != nil {
		items, _, _ := parse(body)
		return items, nil
	}
	select {
	case p.slot <- struct{}{}:
		defer func() { <-p.slot }()
	case <-ctx.Done():
		return nil, &upstreamError{msg: "Timed out waiting for earlier PullPush requests to finish"}
	}
	resp, err := p.c.fetch(ctx, pullpushName, u, pullpushTimeout)
	switch {
	case errors.Is(err, errTooLarge):
		return nil, failed("PullPush's answer was over %d MiB.%s", maxBody>>20, narrowingHint)
	case errors.Is(err, context.DeadlineExceeded):
		return nil, outage("Request to PullPush timed out.%s", narrowingHint)
	case err != nil:
		return nil, outage("Cannot reach PullPush: %v", err)
	case resp.status == 429:
		wait := ""
		if after := resp.header.Get("Retry-After"); after != "" {
			wait = " Wait " + after + " seconds."
		}
		return nil, failed("Rate limited by PullPush (HTTP 429).%s Try again later.", wait)
	}
	items, errText, ok := parse(resp.body)
	switch {
	case !ok:
		return nil, outage("PullPush returned a non-JSON response (HTTP %d, %d bytes). It may be down or blocking this server", resp.status, len(resp.body))
	case resp.status != 200 || errText != "":
		return nil, failed("PullPush error (HTTP %d): %s", resp.status, or(errText, "no detail"))
	}
	p.c.remember(u, resp.body)
	return items, nil
}

// ---- Dates ----

var relativeRE = regexp.MustCompile(`^(\d{1,6})\s*(s|secs?|seconds?|m|mins?|minutes?|h|hours?|d|days?|w|weeks?|mo|months?|y|years?)$`)

// epoch converts what after and before accept (epoch, ISO date, or an age such
// as 3d) into epoch seconds, the only form PullPush takes.
func (p *pullpush) epoch(name, value string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", nil
	}
	if len(text) >= 8 {
		if n, err := strconv.ParseInt(text, 10, 64); err == nil && n > 0 {
			return text, nil
		}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02", "2006-01"} {
		if t, err := time.Parse(layout, text); err == nil { // UTC unless the text says otherwise
			return strconv.FormatInt(t.Unix(), 10), nil
		}
	}
	if m := relativeRE.FindStringSubmatch(strings.ToLower(text)); m != nil {
		n, _ := strconv.Atoi(m[1])
		now := p.now().UTC()
		var t time.Time
		switch unit := m[2]; {
		case strings.HasPrefix(unit, "mo"):
			t = now.AddDate(0, -n, 0)
		case unit[0] == 'y':
			t = now.AddDate(-n, 0, 0)
		default:
			size := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[unit[0]]
			t = now.Add(-time.Duration(n) * size)
		}
		return strconv.FormatInt(t.Unix(), 10), nil
	}
	return "", badArgf("`%s` must be epoch seconds, an ISO date such as 2020-01-31, or an age such as 3d or 1year; got %q.", name, value)
}

func (p *pullpush) span(after, before string) (string, string, error) {
	a, err := p.epoch("after", after)
	if err != nil {
		return "", "", err
	}
	b, err := p.epoch("before", before)
	return a, b, err
}

// ---- Lookups and searches ----

// project keeps the requested fields; PullPush has no parameter for that.
func project(items []thing, fields string) []thing {
	var keep []string
	for _, f := range strings.Split(fields, ",") {
		if f = strings.TrimSpace(f); f != "" {
			keep = append(keep, f)
		}
	}
	if len(keep) == 0 {
		return items
	}
	out := make([]thing, len(items))
	for i, item := range items {
		out[i] = maps.Clone(item)
		maps.DeleteFunc(out[i], func(k string, _ any) bool { return !slices.Contains(keep, k) })
	}
	return out
}

// byIDs looks ids up a request's worth at a time, answering in the order asked.
func (p *pullpush) byIDs(ctx context.Context, path string, ids []string, fields string) (*Result, error) {
	found := map[string]thing{}
	for chunk := range slices.Chunk(ids, pageSize) {
		items, err := p.get(ctx, path, values("ids", strings.Join(chunk, ","), "size", strconv.Itoa(len(chunk))))
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			found[str(item, "id")] = item
		}
	}
	r := &Result{Source: pullpushName}
	for _, id := range ids {
		if item, ok := found[id]; ok {
			r.Items = append(r.Items, item)
			delete(found, id)
		}
	}
	r.Items = project(r.Items, fields)
	return r, nil
}

func (p *pullpush) Posts(ctx context.Context, ids []string, fields string) (*Result, error) {
	return p.byIDs(ctx, "/topic", ids, fields)
}

func (p *pullpush) Comments(ctx context.Context, ids []string, fields string) (*Result, error) {
	return p.byIDs(ctx, "/comment", ids, fields)
}

func (p *pullpush) search(ctx context.Context, path string, q url.Values, fields string) (*Result, error) {
	items, err := p.get(ctx, path, q)
	if err != nil {
		return nil, err
	}
	return &Result{Source: pullpushName, Items: project(items, fields)}, nil
}

func (p *pullpush) SearchPosts(ctx context.Context, q PostSearch) (*Result, error) {
	if q.URL != "" {
		return nil, &unsupportedError{"Filtering posts by `url`"}
	}
	after, before, err := p.span(q.After, q.Before)
	if err != nil {
		return nil, err
	}
	return p.search(ctx, "/topic", values(
		"subreddit", q.Subreddit, "author", q.Author, "q", q.Query, "title", q.Title, "selftext", q.Selftext,
		"after", after, "before", before, "size", strconv.Itoa(q.Limit), "sort", q.Sort), q.Fields)
}

func (p *pullpush) SearchComments(ctx context.Context, q CommentSearch) (*Result, error) {
	if q.ParentID != "" {
		return nil, &unsupportedError{"Filtering comments by `parent_id` (get_thread with `parent_id` does work)"}
	}
	after, before, err := p.span(q.After, q.Before)
	if err != nil {
		return nil, err
	}
	return p.search(ctx, "/comment", values(
		"subreddit", q.Subreddit, "author", q.Author, "q", q.Body, "link_id", q.LinkID,
		"after", after, "before", before, "size", strconv.Itoa(q.Limit), "sort", q.Sort), q.Fields)
}

func (p *pullpush) SearchSubreddits(context.Context, SubredditSearch) (*Result, error) {
	return nil, &unsupportedError{"Subreddit search"}
}

func (p *pullpush) ResolveShare(context.Context, string) (string, error) {
	return "", &unsupportedError{"Resolving a share link (/s/...); open it in a browser and pass the full /comments/ URL, or"}
}

// ---- Threads ----

// bare turns a link_id or parent_id into a bare id, and says whether it was a
// post. Old records have some as numbers.
func bare(v any) (id string, isPost bool) {
	switch v := v.(type) {
	case string:
		if rest, ok := strings.CutPrefix(v, "t3_"); ok {
			return rest, true
		}
		return strings.TrimPrefix(v, "t1_"), false
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return strconv.FormatInt(n, 36), false
		}
	}
	return "", false
}

func created(t thing) int64 {
	f, _ := num(t["created_utc"])
	return int64(f)
}

// page reads a thread's comments oldest first, as the documentation describes:
// the next page starts at the last second held, naming the ids of that second to
// leave out. It stops when enough says so or nothing new comes back.
func (p *pullpush) page(ctx context.Context, post string, after int64, size func(held int) int, enough func([]thing) bool) ([]thing, error) {
	var held []thing
	seen := map[string]bool{}
	boundary := after
	for !enough(held) {
		q := values("link_id", post, "sort", "asc", "size", strconv.Itoa(size(len(held))))
		if boundary > 0 {
			q.Set("after", strconv.FormatInt(boundary, 10))
		}
		var exclude []string
		for _, c := range held {
			if created(c) == boundary {
				exclude = append(exclude, str(c, "id"))
			}
		}
		if len(exclude) > 0 {
			q.Set("exclude_ids", strings.Join(exclude, ","))
		}
		items, err := p.get(ctx, "/comment", q)
		if err != nil {
			return held, err
		}
		added := 0
		for _, c := range items {
			if id := str(c, "id"); id != "" && !seen[id] {
				seen[id] = true
				held = append(held, c)
				boundary = max(boundary, created(c))
				added++
			}
		}
		if added == 0 {
			break
		}
	}
	return held, nil
}

// subtree picks a comment and its replies, however the pages ordered ties.
func subtree(focus thing, comments []thing) []thing {
	in := map[string]bool{str(focus, "id"): true}
	out := []thing{focus}
	for again := true; again; {
		again = false
		for _, c := range comments {
			id := str(c, "id")
			parent, isPost := bare(c["parent_id"])
			if !in[id] && !isPost && in[parent] {
				in[id], again = true, true
				out = append(out, c)
			}
		}
	}
	return out
}

// buildTree nests a flat list by parent_id, oldest first. Replies whose parent
// is not in the list go to the top, and are counted.
func buildTree(comments []thing, root string) (tree []any, orphans int) {
	sorted := slices.Clone(comments)
	slices.SortStableFunc(sorted, func(a, b thing) int { return int(max(-1, min(1, created(a)-created(b)))) })
	replies := map[string][]thing{}
	have := map[string]bool{}
	for _, c := range sorted {
		have[str(c, "id")] = true
	}
	var top []thing
	for _, c := range sorted {
		parent, isPost := bare(c["parent_id"])
		switch {
		case str(c, "id") == root || isPost || parent == "":
			top = append(top, c)
		case have[parent]:
			replies[parent] = append(replies[parent], c)
		default:
			orphans++
			top = append(top, c)
		}
	}
	var node func(c thing) any
	node = func(c thing) any {
		data := maps.Clone(c)
		data["replies"] = ""
		if list := replies[str(c, "id")]; len(list) > 0 {
			kids := make([]any, len(list))
			for i, r := range list {
				kids[i] = node(r)
			}
			data["replies"] = thing{"kind": "Listing", "data": thing{"children": kids}}
		}
		return thing{"kind": "t1", "data": data}
	}
	for _, c := range top {
		tree = append(tree, node(c))
	}
	return tree, orphans
}

func (p *pullpush) Thread(ctx context.Context, q ThreadQuery) (*Result, error) {
	post := q.Post
	var focus thing
	if q.Focus != "" {
		found, err := p.byIDs(ctx, "/comment", []string{q.Focus}, "")
		if err != nil {
			return nil, err
		}
		if len(found.Items) == 0 {
			return nil, failed("Comment %s not found in the PullPush archive.", q.Focus)
		}
		focus = found.Items[0]
		link, _ := bare(focus["link_id"])
		if post == "" {
			post = link
		} else if link != post {
			return nil, badArgf("Comment %s belongs to post %s, not %s.", q.Focus, link, post)
		}
	}
	posts, err := p.byIDs(ctx, "/topic", []string{post}, "")
	if err != nil {
		return nil, err
	}
	if len(posts.Items) == 0 {
		return nil, failed("Post %s not found in the PullPush archive. Its newest posts lag well behind Reddit.", post)
	}
	r := &Result{Source: pullpushName, Post: posts.Items[0]}
	if q.Limit == 0 {
		return r, nil
	}

	var kept []thing
	var pageErr error
	cutShort := false
	if focus == nil {
		var all []thing
		// One more than wanted shows whether the limit cut anything off.
		all, pageErr = p.page(ctx, post, 0,
			func(held int) int { return max(1, min(pageSize, q.Limit+1-held)) },
			func(held []thing) bool { return len(held) > q.Limit })
		kept, cutShort = all[:min(len(all), q.Limit)], len(all) > q.Limit
	} else {
		pages, stopped := 0, false
		var all []thing
		all, pageErr = p.page(ctx, post, created(focus),
			func(int) int { pages++; return pageSize },
			func(held []thing) bool {
				if len(subtree(focus, held)) > q.Limit {
					return true
				}
				stopped = pages >= focusScanPages
				return stopped
			})
		found := subtree(focus, all)
		kept, cutShort = found[:min(len(found), q.Limit)], len(found) > q.Limit
		if stopped {
			r.Notes = append(r.Notes, fmt.Sprintf("Incomplete: stopped looking for replies after reading %d comments of the thread.", len(all)))
		}
	}
	if pageErr != nil {
		if len(kept) == 0 {
			return nil, pageErr
		}
		r.Notes = append(r.Notes, fmt.Sprintf("Incomplete: only %d comments could be fetched before an error: %v", len(kept), pageErr))
	}
	if cutShort {
		r.Notes = append(r.Notes, fmt.Sprintf("`comment_limit` cut this short: these are the %d earliest of more comments. Raise `comment_limit` for the rest.", len(kept)))
	}
	tree, orphans := buildTree(kept, q.Focus)
	r.Tree = tree
	if orphans > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d replies whose parent is not among these are shown at the top level.", orphans))
	}
	return r, nil
}
