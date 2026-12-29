package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	m.Run()
}

// fake is an httptest server that records what was asked.
type fake struct {
	*httptest.Server
	mu    sync.Mutex
	calls []*url.URL
	agent string
}

func newFake(t *testing.T, h http.HandlerFunc) *fake {
	f := &fake{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.URL)
		f.agent = r.UserAgent()
		f.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func data(w http.ResponseWriter, items ...thing) {
	if items == nil {
		items = []thing{}
	}
	json.NewEncoder(w).Encode(map[string]any{"data": items}) //nolint:errcheck
}

const (
	down        = `{"data":null,"error":"Technical difficulties"}`
	onePost     = `{"data":[{"id":"abc123","title":"Hello","author":"alice","subreddit":"golang","score":5,"num_comments":2,"created_utc":1346270496.0,"permalink":"/r/golang/comments/abc123/hello/"}]}`
	nothing     = `{"data":[]}`
	redirection = "loop"
)

func arcticAt(base string) *arctic {
	return &arctic{c: newClient(), base: base, timeout: 5 * time.Second}
}

// pair is auto mode over two fakes, with a clock that can be moved.
func pair(t *testing.T, arcticH, pullH http.HandlerFunc) (*auto, *fake, *fake, *time.Time) {
	a, p := newFake(t, arcticH), newFake(t, pullH)
	c := newClient()
	clock := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	src := &auto{first: &arctic{c: c, base: a.URL, timeout: 5 * time.Second}, second: newPullpush(c, p.URL), now: func() time.Time { return clock }}
	return src, a, p, &clock
}

func search(s Source, sub string) (*Result, error) {
	return s.SearchPosts(context.Background(), PostSearch{Subreddit: sub, Limit: 25})
}

func TestOutagesFallBack(t *testing.T) {
	loop := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusMovedPermanently)
	}
	for name, c := range map[string]struct {
		h     http.HandlerFunc
		tries int
	}{
		"technical difficulties": {reply(500, down), 2},
		"difficulties with 200":  {reply(200, down), 1},
		"redirect loop":          {loop, 1},
		"bare 503":               {reply(503, "Service Unavailable"), 2},
		"error page":             {reply(200, "<html>down</html>"), 1},
		"challenge page":         {reply(403, "<html>Just a moment...</html>"), 1},
		"unexpected shape":       {reply(200, `{"posts":[]}`), 1},
	} {
		t.Run(name, func(t *testing.T) {
			src, a, _, _ := pair(t, c.h, reply(200, onePost))
			r, err := search(src, "golang")
			if err != nil || r.Source != pullpushName || len(r.Items) != 1 {
				t.Fatalf("r = %+v, err = %v", r, err)
			}
			if a.count() != c.tries {
				t.Errorf("Arctic Shift was asked %d times, want %d", a.count(), c.tries)
			}
		})
	}
}

func TestUnreachableFallsBack(t *testing.T) {
	src, a, _, _ := pair(t, reply(200, nothing), reply(200, onePost))
	a.Close()
	if r, err := search(src, "golang"); err != nil || r.Source != pullpushName {
		t.Fatalf("r = %+v, err = %v", r, err)
	}
}

func TestSkipWindow(t *testing.T) {
	healthy := false
	src, a, _, clock := pair(t, func(w http.ResponseWriter, _ *http.Request) {
		if !healthy {
			w.WriteHeader(500)
			io.WriteString(w, down)
			return
		}
		io.WriteString(w, onePost)
	}, reply(200, onePost))

	mustSearch := func(sub, want string, asked int) {
		t.Helper()
		r, err := search(src, sub)
		if err != nil || r.Source != want || a.count() != asked {
			t.Fatalf("source %v err %v, Arctic Shift asked %d times; want %s, %d", r, err, a.count(), want, asked)
		}
	}
	mustSearch("one", pullpushName, 2)
	healthy = true
	*clock = clock.Add(skipFor - time.Second)
	mustSearch("two", pullpushName, 2) // still skipped, though it is back
	*clock = clock.Add(2 * time.Second)
	mustSearch("three", arcticName, 3)
}

func TestNoFallbackWithoutAnOutage(t *testing.T) {
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"bad request": {reply(400, `{"data":null,"error":"Unknown parameter"}`), "Unknown parameter"},
		"slow query":  {reply(422, `{"data":null,"error":"Timeout. Maybe slow down a bit"}`), "narrowing"},
		"rate limit": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Reset", "22")
			w.WriteHeader(429)
		}, "22 seconds"},
	} {
		t.Run(name, func(t *testing.T) {
			src, a, p, _ := pair(t, c.h, reply(200, onePost))
			_, err := search(src, "golang")
			if err == nil || !strings.Contains(err.Error(), c.want) || p.count() != 0 {
				t.Fatalf("err = %v, PullPush asked %d times", err, p.count())
			}
			if name == "rate limit" && a.count() != 1 {
				t.Errorf("a 429 was retried: %d requests", a.count())
			}
			if _, down := src.down(); down {
				t.Error("Arctic Shift was marked down")
			}
		})
	}
}

func TestPullPushFailures(t *testing.T) {
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"rate limit": {reply(429, "slow"), "429"},
		"not json":   {reply(403, "<html>Just a moment...</html>"), "non-JSON"},
		"error":      {reply(400, `{"error":"Invalid integer - abc"}`), "Invalid integer"},
	} {
		t.Run(name, func(t *testing.T) {
			src, _, p, _ := pair(t, reply(500, down), c.h)
			_, err := search(src, "golang")
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "Arctic Shift is also unavailable") {
				t.Fatalf("err = %v", err)
			}
			if p.count() != 1 {
				t.Errorf("PullPush asked %d times", p.count())
			}
		})
	}
}

func TestWhatNeedsArcticShiftSaysSo(t *testing.T) {
	src, _, p, _ := pair(t, reply(500, down), reply(200, nothing))
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"subreddit search": func() error { _, err := src.SearchSubreddits(ctx, SubredditSearch{Limit: 25}); return err },
		"share link":       func() error { _, err := src.ResolveShare(ctx, "/r/x/s/abc"); return err },
		"url":              func() error { _, err := src.SearchPosts(ctx, PostSearch{URL: "example.com", Limit: 25}); return err },
		"parent_id":        func() error { _, err := src.SearchComments(ctx, CommentSearch{ParentID: "abc", Limit: 25}); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "needs Arctic Shift") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if p.count() != 0 {
		t.Errorf("PullPush was asked %d times with a filter left out", p.count())
	}
}

func TestPullPushParameters(t *testing.T) {
	p := newFake(t, reply(200, onePost))
	src := newPullpush(newClient(), p.URL)
	src.now = func() time.Time { return time.Unix(1_600_000_000, 0) }
	r, err := src.SearchPosts(context.Background(), PostSearch{Subreddit: "golang", Query: "generics", After: "2020-01-01", Before: "3d", Limit: 10, Sort: "asc", Fields: "id,title"})
	if err != nil {
		t.Fatal(err)
	}
	want := "after=1577836800&before=1599740800&q=generics&size=10&sort=asc&subreddit=golang"
	if got := p.calls[0].Query().Encode(); got != want || p.calls[0].Path != "/topic" {
		t.Errorf("%s?%s, want /topic?%s", p.calls[0].Path, got, want)
	}
	if len(r.Items[0]) != 2 {
		t.Errorf("fields were not applied: %v", r.Items[0])
	}
	if !strings.HasPrefix(p.agent, "reddit-mcp/") {
		t.Errorf("User-Agent %q", p.agent)
	}
	if _, err := src.SearchComments(context.Background(), CommentSearch{Body: "hi", LinkID: "abc123", Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if got := p.calls[1].Query().Encode(); got != "link_id=abc123&q=hi&size=5" {
		t.Errorf("comment query %s", got)
	}
	var arg *argError
	if _, err := src.SearchPosts(context.Background(), PostSearch{After: "last tuesday", Limit: 5}); !errors.As(err, &arg) {
		t.Errorf("a date it cannot read: %v", err)
	}
}

func TestIDsAreBareAndChunked(t *testing.T) {
	p := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("ids"), ",")
		if len(ids) > 100 {
			t.Errorf("%d ids in one request", len(ids))
		}
		slices.Reverse(ids)
		var out []thing
		for _, id := range ids {
			out = append(out, thing{"id": id})
		}
		data(w, out...)
	})
	var ids []string
	for i := range 250 {
		ids = append(ids, "a"+strconv.Itoa(i))
	}
	r, err := newPullpush(newClient(), p.URL).Posts(context.Background(), ids, "")
	if err != nil || len(r.Items) != 250 || p.count() != 3 {
		t.Fatalf("%d items in %d requests, %v", len(r.Items), p.count(), err)
	}
	if str(r.Items[0], "id") != "a0" || str(r.Items[249], "id") != "a249" {
		t.Error("not in the order asked")
	}
}

func TestRepeatLookupsAreCached(t *testing.T) {
	p := newFake(t, reply(200, onePost))
	src := newPullpush(newClient(), p.URL)
	for range 3 {
		if _, err := src.Posts(context.Background(), []string{"abc123"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if p.count() != 1 {
		t.Errorf("%d requests", p.count())
	}
}

func TestArcticPacing(t *testing.T) {
	a := newFake(t, reply(200, onePost))
	src := arcticAt(a.URL)
	src.pace = 60 * time.Millisecond
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			search(src, fmt.Sprint("sub", i)) //nolint:errcheck
		}()
	}
	wg.Wait()
	if d := time.Since(start); d < 120*time.Millisecond {
		t.Errorf("three requests took only %s", d)
	}
}

// thread serves a post and its comments the way PullPush's documentation says:
// inclusive after, exclude_ids, oldest first, at most size.
func thread(t *testing.T, comments []thing) *fake {
	return newFake(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/topic" {
			io.WriteString(w, onePost)
			return
		}
		size, _ := strconv.Atoi(q.Get("size"))
		if size < 1 || size > 100 {
			t.Errorf("size %q", q.Get("size"))
		}
		after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
		exclude := strings.Split(q.Get("exclude_ids"), ",")
		var out []thing
		for _, c := range comments {
			if ids := q.Get("ids"); ids != "" {
				if slices.Contains(strings.Split(ids, ","), str(c, "id")) {
					out = append(out, c)
				}
				continue
			}
			if created(c) >= after && !slices.Contains(exclude, str(c, "id")) && len(out) < size {
				out = append(out, c)
			}
		}
		data(w, out...)
	})
}

// tied is 250 comments of which 150 share one second, with created_utc as PullPush sends it: text.
func tied() []thing {
	var comments []thing
	for i := range 250 {
		at := 1000 + i
		if i >= 40 && i < 190 {
			at = 1040
		}
		if i >= 190 {
			at = 1100 + i
		}
		parent := "t3_abc123"
		if i%2 == 1 {
			parent = fmt.Sprintf("t1_c%03d", i-1)
		}
		comments = append(comments, thing{"id": fmt.Sprintf("c%03d", i), "parent_id": parent, "link_id": "t3_abc123",
			"body": fmt.Sprintf("comment %d", i), "author": "bob", "score": i, "created_utc": strconv.Itoa(at)})
	}
	return comments
}

func countNodes(tree []any) int {
	n := 0
	for _, node := range tree {
		d, _ := node.(thing)["data"].(thing)
		n += 1 + countNodes(children(d))
	}
	return n
}

func TestPagingWithTiedTimestamps(t *testing.T) {
	p := thread(t, tied())
	r, err := newPullpush(newClient(), p.URL).Thread(context.Background(), ThreadQuery{Post: "abc123", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if n := countNodes(r.Tree); n != 250 || len(r.Tree) != 125 || len(r.Notes) != 0 {
		t.Errorf("%d comments, %d at the top, notes %v", n, len(r.Tree), r.Notes)
	}
}

func TestCommentLimitSaysItCut(t *testing.T) {
	for _, limit := range []int{1, 100, 150, 249} {
		p := thread(t, tied())
		r, err := newPullpush(newClient(), p.URL).Thread(context.Background(), ThreadQuery{Post: "abc123", Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if n := countNodes(r.Tree); n != limit || !strings.Contains(strings.Join(r.Notes, " "), "cut this short") {
			t.Errorf("limit %d: %d comments, notes %v", limit, n, r.Notes)
		}
	}
	p := thread(t, tied())
	r, _ := newPullpush(newClient(), p.URL).Thread(context.Background(), ThreadQuery{Post: "abc123", Limit: 250})
	if len(r.Notes) != 0 {
		t.Errorf("a limit that fits: %v", r.Notes)
	}
	r, _ = newPullpush(newClient(), p.URL).Thread(context.Background(), ThreadQuery{Post: "abc123"})
	if r.Tree != nil || r.Post == nil {
		t.Errorf("limit 0: %+v", r)
	}
}

func TestFocusOnOneComment(t *testing.T) {
	comments := []thing{
		{"id": "a1", "link_id": "t3_abc123", "parent_id": "t3_abc123", "created_utc": 10},
		{"id": "b1", "link_id": "t3_abc123", "parent_id": "t3_abc123", "created_utc": 11},
		// A reply listed before its parent, in the same second.
		{"id": "a3", "link_id": "t3_abc123", "parent_id": "t1_a2", "created_utc": 12.0},
		{"id": "a2", "link_id": "t3_abc123", "parent_id": "t1_a1", "created_utc": "12"},
		{"id": "b2", "link_id": "t3_abc123", "parent_id": "t1_b1", "created_utc": 13},
	}
	src := newPullpush(newClient(), thread(t, comments).URL)
	r, err := src.Thread(context.Background(), ThreadQuery{Focus: "a1", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if countNodes(r.Tree) != 3 || len(r.Tree) != 1 {
		t.Errorf("tree %v", r.Tree)
	}
	if _, err := src.Thread(context.Background(), ThreadQuery{Post: "zzz", Focus: "a1", Limit: 5}); err == nil {
		t.Error("a comment of another post was accepted")
	}
}

func TestPartialThreadSaysSo(t *testing.T) {
	calls := 0
	all := tied()
	p := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/topic" {
			io.WriteString(w, onePost)
			return
		}
		if calls++; calls > 1 {
			w.WriteHeader(429)
			return
		}
		data(w, all[:100]...)
	})
	r, err := newPullpush(newClient(), p.URL).Thread(context.Background(), ThreadQuery{Post: "abc123", Limit: 500})
	if err != nil || countNodes(r.Tree) != 100 || !strings.Contains(strings.Join(r.Notes, " "), "Incomplete") {
		t.Fatalf("%v, notes %v", err, r.Notes)
	}
}

func TestArcticThread(t *testing.T) {
	a := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/comments/ids":
			io.WriteString(w, `{"data":[{"link_id":"t3_abc123"}]}`)
		case "/api/posts/ids":
			io.WriteString(w, onePost)
		case "/api/comments/tree":
			io.WriteString(w, `{"data":[{"kind":"t1","data":{"id":"c1","author":"bob","body":"hi","score":3,"replies":""}},{"kind":"more","data":{"count":6}}]}`)
		}
	})
	r, err := arcticAt(a.URL).Thread(context.Background(), ThreadQuery{Focus: "c1", Limit: 50})
	if err != nil || len(r.Tree) != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	if got := a.calls[2].Query().Encode(); got != "limit=50&link_id=t3_abc123&parent_id=t1_c1" {
		t.Errorf("tree query %s", got)
	}
}
