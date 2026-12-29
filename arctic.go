package main

// Arctic Shift, following api.py and server.py of ekatiyar/simple-reddit-mcp.

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	arcticURL  = "https://arctic-shift.photon-reddit.com"
	arcticPace = 400 * time.Millisecond // keeps under its burst limit
)

type arctic struct {
	c       *client
	base    string
	pace    time.Duration
	timeout time.Duration

	mu   sync.Mutex
	next time.Time
}

// wait spaces requests out across the process.
func (a *arctic) wait(ctx context.Context) error {
	a.mu.Lock()
	now := time.Now()
	at := now
	if a.next.After(now) {
		at = a.next
	}
	a.next = at.Add(a.pace)
	a.mu.Unlock()
	return sleep(ctx, at.Sub(now))
}

const narrowingHint = " Try narrowing the query: add `subreddit`, `author`, or an `after`/`before` date range, or lower `limit`."

func arcticMessage(status int, errText string, body []byte) string {
	if errText == "" {
		errText = strings.TrimSpace(cut(string(body), 200))
	}
	msg := "Arctic Shift error (HTTP " + strconv.Itoa(status) + "): " + or(errText, "no detail")
	lower := strings.ToLower(msg)
	for _, w := range []string{"timeout", "timed out", "slow down"} {
		if strings.Contains(lower, w) {
			return msg + narrowingHint
		}
	}
	return msg
}

func (a *arctic) get(ctx context.Context, path string, q url.Values) (any, error) {
	u := a.base + path + "?" + q.Encode()
	if body := a.c.cached(u); body != nil {
		data, _, _ := envelope(body)
		return data, nil
	}
	for attempt := 1; ; attempt++ {
		if err := a.wait(ctx); err != nil {
			return nil, err
		}
		resp, err := a.c.fetch(ctx, arcticName, u, a.timeout)
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			return nil, ctx.Err()
		case errors.Is(err, errTooLarge):
			return nil, failed("Arctic Shift's answer was over %d MiB.%s", maxBody>>20, narrowingHint)
		case errors.Is(err, context.DeadlineExceeded):
			return nil, outage("Request to Arctic Shift timed out.%s", narrowingHint)
		case err != nil:
			return nil, outage("Cannot reach Arctic Shift: %v", err)
		case resp.status/100 == 3:
			return nil, outage("Arctic Shift answered with a redirect (HTTP %d), which it does when it is down", resp.status)
		case resp.status == 429:
			wait := "a while"
			if reset := resp.header.Get("X-RateLimit-Reset"); reset != "" {
				wait = reset + " seconds"
			}
			return nil, failed("Rate limited by Arctic Shift (HTTP 429). Wait %s before retrying.", wait)
		}
		data, errText, ok := envelope(resp.body)
		if resp.status == 422 || resp.status >= 500 {
			// A 422 is usually a cold query planner, not a bad query.
			if attempt == 1 {
				continue
			}
			if resp.status >= 500 {
				return nil, &upstreamError{msg: arcticMessage(resp.status, errText, resp.body), outage: true}
			}
			return nil, failed("%s", arcticMessage(resp.status, errText, resp.body))
		}
		switch {
		case !ok:
			return nil, outage("Arctic Shift returned a non-JSON response (HTTP %d, %d bytes). The service may be down or behind an error page", resp.status, len(resp.body))
		case strings.Contains(strings.ToLower(errText), "technical difficulties"):
			return nil, outage("Arctic Shift reports: %s", errText)
		case resp.status != 200 || errText != "":
			return nil, failed("%s", arcticMessage(resp.status, errText, resp.body))
		}
		a.c.remember(u, resp.body)
		return data, nil
	}
}

func (a *arctic) list(ctx context.Context, path string, q url.Values) ([]thing, error) {
	data, err := a.get(ctx, path, q)
	if err != nil {
		return nil, err
	}
	items, ok := things(data)
	if !ok {
		return nil, outage("Arctic Shift returned an unexpected JSON shape")
	}
	return items, nil
}

// values drops the empty ones.
func values(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func prefixed(kind string, ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = kind + "_" + id
	}
	return strings.Join(out, ",")
}

func withPrefix(kind, id string) string {
	if id == "" {
		return ""
	}
	return kind + "_" + id
}

func (a *arctic) Thread(ctx context.Context, q ThreadQuery) (*Result, error) {
	post := q.Post
	if post == "" {
		found, err := a.list(ctx, "/api/comments/ids", values("ids", "t1_"+q.Focus, "fields", "link_id"))
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, failed("Comment %s not found in the Arctic Shift archive.", q.Focus)
		}
		post = strings.TrimPrefix(str(found[0], "link_id"), "t3_")
	}
	posts, err := a.list(ctx, "/api/posts/ids", values("ids", "t3_"+post))
	if err != nil {
		return nil, err
	}
	if len(posts) == 0 {
		return nil, failed("Post %s not found in the Arctic Shift archive. Very new posts can take a few minutes to appear; deleted posts may never appear.", post)
	}
	r := &Result{Source: arcticName, Post: posts[0]}
	if q.Limit == 0 {
		return r, nil
	}
	data, err := a.get(ctx, "/api/comments/tree", values("link_id", "t3_"+post, "parent_id", withPrefix("t1", q.Focus), "limit", strconv.Itoa(q.Limit)))
	if err != nil {
		return nil, err
	}
	tree, ok := data.([]any)
	if !ok && data != nil {
		return nil, outage("Arctic Shift returned an unexpected JSON shape")
	}
	r.Tree = tree
	return r, nil
}

func (a *arctic) result(ctx context.Context, path string, q url.Values) (*Result, error) {
	items, err := a.list(ctx, path, q)
	if err != nil {
		return nil, err
	}
	return &Result{Source: arcticName, Items: items}, nil
}

func (a *arctic) Posts(ctx context.Context, ids []string, fields string) (*Result, error) {
	return a.result(ctx, "/api/posts/ids", values("ids", prefixed("t3", ids), "fields", fields))
}

func (a *arctic) Comments(ctx context.Context, ids []string, fields string) (*Result, error) {
	return a.result(ctx, "/api/comments/ids", values("ids", prefixed("t1", ids), "fields", fields))
}

func (a *arctic) SearchPosts(ctx context.Context, q PostSearch) (*Result, error) {
	return a.result(ctx, "/api/posts/search", values(
		"subreddit", q.Subreddit, "author", q.Author, "query", q.Query, "title", q.Title,
		"selftext", q.Selftext, "url", q.URL, "after", q.After, "before", q.Before,
		"limit", strconv.Itoa(q.Limit), "sort", q.Sort, "fields", q.Fields))
}

func (a *arctic) SearchComments(ctx context.Context, q CommentSearch) (*Result, error) {
	return a.result(ctx, "/api/comments/search", values(
		"subreddit", q.Subreddit, "author", q.Author, "body", q.Body,
		"link_id", withPrefix("t3", q.LinkID), "parent_id", withPrefix("t1", q.ParentID),
		"after", q.After, "before", q.Before, "limit", strconv.Itoa(q.Limit), "sort", q.Sort, "fields", q.Fields))
}

func (a *arctic) SearchSubreddits(ctx context.Context, q SubredditSearch) (*Result, error) {
	v := values("subreddit", q.Subreddit, "subreddit_prefix", q.Prefix, "after", q.After, "before", q.Before,
		"limit", strconv.Itoa(q.Limit), "sort", q.Sort, "sort_type", q.SortType, "fields", q.Fields)
	if q.MinSubscribers != nil {
		v.Set("min_subscribers", strconv.Itoa(*q.MinSubscribers))
	}
	if q.MaxSubscribers != nil {
		v.Set("max_subscribers", strconv.Itoa(*q.MaxSubscribers))
	}
	if q.Over18 != nil {
		v.Set("over18", strconv.FormatBool(*q.Over18))
	}
	return a.result(ctx, "/api/subreddits/search", v)
}

func (a *arctic) ResolveShare(ctx context.Context, path string) (string, error) {
	entries, err := a.list(ctx, "/api/short_links", values("paths", path))
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if resolved := str(e, "resolved_path"); resolved != "" {
			return resolved, nil
		}
	}
	return "", failed("Arctic Shift has not archived the share link %q. Open it in a browser and pass the full /comments/ URL instead.", path)
}
