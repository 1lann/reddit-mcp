package main

// What the two archives have in common: the interface the tools use, the kinds
// of failure, and a small HTTP client with a size cap and a short cache.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"
)

var version = "0.1.0"

var userAgent = "reddit-mcp/" + version + " (+https://github.com/1lann/reddit-mcp)"

const (
	maxBody    = 16 << 20 // bytes of one upstream response
	cacheTTL   = 5 * time.Minute
	cacheBytes = 32 << 20
)

// Source is one Reddit archive. Ids are bare base36.
type Source interface {
	Thread(ctx context.Context, q ThreadQuery) (*Result, error)
	Posts(ctx context.Context, ids []string, fields string) (*Result, error)
	Comments(ctx context.Context, ids []string, fields string) (*Result, error)
	SearchPosts(ctx context.Context, q PostSearch) (*Result, error)
	SearchComments(ctx context.Context, q CommentSearch) (*Result, error)
	SearchSubreddits(ctx context.Context, q SubredditSearch) (*Result, error)
	// ResolveShare turns the path of a share link into a permalink.
	ResolveShare(ctx context.Context, path string) (string, error)
}

const (
	arcticName   = "Arctic Shift"
	pullpushName = "PullPush"
)

// Result is what a source found.
type Result struct {
	Source string
	Items  []thing // posts, comments or subreddits
	Post   thing   // for a thread
	Tree   []any   // for a thread, in Arctic Shift's shape
	Notes  []string
}

type ThreadQuery struct {
	Post    string // may be empty if Focus is set
	Focus   string // comment whose subtree is wanted
	Limit   int    // most comments to fetch; 0 for the post alone
	SortTop bool
}

type PostSearch struct {
	Subreddit, Author, Query, Title, Selftext, URL, After, Before, Sort, Fields string
	Limit                                                                       int
}

type CommentSearch struct {
	Subreddit, Author, Body, LinkID, ParentID, After, Before, Sort, Fields string
	Limit                                                                  int
}

type SubredditSearch struct {
	Subreddit, Prefix, After, Before, Sort, SortType, Fields string
	MinSubscribers, MaxSubscribers                           *int
	Over18                                                   *bool
	Limit                                                    int
}

// argError is a mistake in the tool's arguments.
type argError struct{ msg string }

func (e *argError) Error() string { return e.msg }

func badArgf(format string, a ...any) error { return &argError{fmt.Sprintf(format, a...)} }

// upstreamError is a failure an archive reported or caused.
type upstreamError struct {
	msg string
	// outage means the service itself is broken, not the request.
	outage bool
}

func (e *upstreamError) Error() string { return e.msg }

func failed(format string, a ...any) error { return &upstreamError{msg: fmt.Sprintf(format, a...)} }

func outage(format string, a ...any) error {
	return &upstreamError{msg: fmt.Sprintf(format, a...), outage: true}
}

func isOutage(err error) bool {
	var u *upstreamError
	return errors.As(err, &u) && u.outage
}

// unsupportedError is something only Arctic Shift can do.
type unsupportedError struct{ what string }

func (e *unsupportedError) Error() string {
	return e.what + " needs Arctic Shift; PullPush cannot do it"
}

type response struct {
	status int
	header http.Header
	body   []byte
}

// client is shared by both sources. Redirects are never followed: neither API
// has any, and Arctic Shift's outage redirects to itself forever.
type client struct {
	http *http.Client

	mu    sync.Mutex
	cache map[string]cached
	size  int
}

type cached struct {
	body    []byte
	expires time.Time
}

func newClient() *client {
	return &client{
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		cache: map[string]cached{},
	}
}

var errTooLarge = errors.New("response too large")

func (c *client) fetch(ctx context.Context, name, rawURL string, timeout time.Duration) (*response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		// Without the address: the query holds what was searched for.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		log.Printf("%s %s error=%v dur=%s", name, req.URL.Path, err, time.Since(start).Round(time.Millisecond))
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	log.Printf("%s %s status=%d bytes=%d dur=%s", name, req.URL.Path, resp.StatusCode, len(body), time.Since(start).Round(time.Millisecond))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, errTooLarge
	}
	return &response{resp.StatusCode, resp.Header, body}, nil
}

func (c *client) cached(key string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[key]
	if !ok || time.Now().After(e.expires) {
		return nil
	}
	return e.body
}

// remember keeps a good answer for repeat lookups.
func (c *client) remember(key string, body []byte) {
	if len(body) > cacheBytes/4 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size -= len(c.cache[key].body)
	delete(c.cache, key)
	now := time.Now()
	for k, e := range c.cache {
		if now.After(e.expires) {
			c.size -= len(e.body)
			delete(c.cache, k)
		}
	}
	for k, e := range c.cache { // in no particular order
		if c.size+len(body) <= cacheBytes && len(c.cache) < 500 {
			break
		}
		c.size -= len(e.body)
		delete(c.cache, k)
	}
	c.cache[key] = cached{body, now.Add(cacheTTL)}
	c.size += len(body)
}

// envelope is {"data": ..., "error": ...}, with numbers kept as sent.
func envelope(body []byte) (data any, errText string, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m == nil {
		return nil, "", false
	}
	switch e := m["error"].(type) {
	case nil:
	case string:
		errText = e
	default:
		b, _ := json.Marshal(e)
		errText = string(b)
	}
	data, has := m["data"]
	return data, errText, has || errText != ""
}

// things reads a list of objects.
func things(data any) ([]thing, bool) {
	if data == nil {
		return nil, true
	}
	list, ok := data.([]any)
	if !ok {
		return nil, false
	}
	out := make([]thing, 0, len(list))
	for _, v := range list {
		t, ok := v.(thing)
		if !ok {
			return nil, false
		}
		out = append(out, t)
	}
	return out, true
}

// sleep waits unless the context ends first.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
