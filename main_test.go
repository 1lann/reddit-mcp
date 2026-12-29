package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/1lann/reddit-mcp/oauth"
)

func connect(t *testing.T, endpoint string, client *http.Client) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}, nil)
	if err == nil {
		t.Cleanup(func() { s.Close() })
	}
	return s, err
}

func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

// tools serves the MCP handler without sign-in, over the given source.
func session(t *testing.T, src Source) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(newMCPHandler(src, slog.New(slog.DiscardHandler)))
	t.Cleanup(ts.Close)
	s, err := connect(t, ts.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSixReadOnlyTools(t *testing.T) {
	s := session(t, arcticAt("http://unused.invalid"))
	list, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint || !strings.Contains(tool.Description, "36h") {
			t.Errorf("%s: %+v", tool.Name, tool.Annotations)
		}
	}
	slices.Sort(names)
	want := []string{"get_comments", "get_posts", "get_thread", "search_comments", "search_posts", "search_subreddits"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %v", names)
	}
}

func TestEveryAnswerNamesItsSource(t *testing.T) {
	src, _, _, _ := pair(t, reply(500, down), thread(t, []thing{
		{"id": "c1", "link_id": "t3_abc123", "parent_id": "t3_abc123", "body": "first", "author": "bob", "score": 1, "created_utc": "1346270539"},
		{"id": "c2", "link_id": "t3_abc123", "parent_id": "t1_c1", "body": "second", "author": "carol", "score": 9, "created_utc": "1346270540"},
	}).Config.Handler.ServeHTTP)
	s := session(t, src)

	text, isErr := call(t, s, "get_thread", map[string]any{"url_or_id": "https://www.reddit.com/r/golang/comments/abc123/hello/"})
	for _, want := range []string{"_Source: PullPush.", "as of when", "# Hello", "r/golang | u/alice | 5 points", "(2012-08-29)", "- **u/bob (1 pts", "  - **u/carol (9 pts"} {
		if isErr || !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "36h") {
		t.Error("Arctic Shift's caveat on a PullPush answer")
	}
	raw, _ := call(t, s, "get_posts", map[string]any{"ids": "t3_abc123", "raw": true})
	var out struct{ Source string }
	if json.Unmarshal([]byte(raw), &out) != nil || out.Source != pullpushName {
		t.Errorf("raw: %s", raw)
	}
	short, _ := call(t, s, "get_thread", map[string]any{"url_or_id": "abc123", "max_chars": 120})
	if !strings.Contains(short, "Source: PullPush") || !strings.Contains(short, "output truncated at 120") || !strings.Contains(short, "comment_limit") {
		t.Errorf("truncated: %s", short)
	}
}

func TestToolErrors(t *testing.T) {
	src, _, _, _ := pair(t, reply(500, down), reply(503, "down"))
	s := session(t, src)
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_thread", map[string]any{"url_or_id": "not a url"}, "url_or_id"},
		{"get_thread", map[string]any{"url_or_id": "abc123", "comment_limit": 25001}, "comment_limit"},
		{"get_thread", map[string]any{"url_or_id": "abc123"}, "PullPush"},
		{"search_posts", map[string]any{"limit": 101}, "between 1 and 100"},
		{"search_posts", map[string]any{"limit": 0}, "between 1 and 100"},
		{"search_posts", map[string]any{"sort": "top"}, "asc or desc"},
		{"search_subreddits", map[string]any{"limit": 1001}, "between 1 and 1000"},
		{"search_subreddits", map[string]any{"subreddit": "golang"}, "needs Arctic Shift"},
		{"get_posts", map[string]any{"ids": "t1_abc"}, "Expected a t3_"},
	} {
		if text, isErr := call(t, s, c.tool, c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s %v: error=%v %s", c.tool, c.args, isErr, text)
		}
	}
}

func TestFreshPostsAreFlagged(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	post := thing{"title": "New", "created_utc": float64(now.Unix() - 3600), "score": 1}
	fresh := renderer{now: func() time.Time { return now }, fresh: true}
	if !strings.Contains(strings.Join(fresh.posts([]thing{post}), "\n"), "placeholders") {
		t.Error("no warning")
	}
}

func TestParseTarget(t *testing.T) {
	const base = "https://www.reddit.com/r/LoremIpsum/comments/abc123x/dolor_sit_amet/"
	resolve := func(_ context.Context, path string) (string, error) {
		if path != "/r/LoremIpsum/s/L0remSh4re" {
			t.Errorf("path %q", path)
		}
		return "/r/LoremIpsum/comments/abc123x/dolor_sit_amet/c0mm3nt?share_id=x", nil
	}
	post, both := target{post: "abc123x"}, target{post: "abc123x", comment: "c0mm3nt"}
	for in, want := range map[string]target{
		base: post, strings.TrimSuffix(base, "/"): post, base + "?utm_source=share&utm_medium=web": post,
		base + "c0mm3nt": both, base + "c0mm3nt/?context=3": both,
		"https://old.reddit.com/r/LoremIpsum/comments/abc123x/": post, "https://www.reddit.com/comments/abc123x": post,
		"/r/LoremIpsum/comments/abc123x/dolor_sit_amet/": post, "https://redd.it/abc123x": post,
		"abc123x": post, "t3_abc123x": post, "  t3_abc123x  ": post, "t1_c0mm3nt": {comment: "c0mm3nt"},
		"https://www.reddit.com/r/LoremIpsum/s/L0remSh4re": both, "/r/LoremIpsum/s/L0remSh4re": both,
	} {
		if got, err := parseTarget(context.Background(), in, resolve); err != nil || got != want {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "   ", "not a url", "https://example.com/x", "https://www.reddit.com/r/LoremIpsum/"} {
		if _, err := parseTarget(context.Background(), in, resolve); err == nil || !strings.Contains(err.Error(), "url_or_id") {
			t.Errorf("%q: %v", in, err)
		}
	}
	if _, err := normalizeIDs(strings.Repeat("abc,", 501), "t3"); err == nil {
		t.Error("over 500 ids")
	}
}

// signedIn goes through the OAuth flow the way Claude does, and returns a token.
func signedIn(t *testing.T, public, private *httptest.Server, origin string) string {
	t.Helper()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	const callback, verifier = "https://claude.ai/api/mcp/auth_callback", "made-up-verifier-made-up-verifier-made-up-verifier"
	decode := func(res *http.Response, err error) map[string]any {
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		json.NewDecoder(res.Body).Decode(&m) //nolint:errcheck
		return m
	}
	client := decode(http.Post(public.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["`+callback+`"]}`)))["client_id"].(string)
	sum := sha256.Sum256([]byte(verifier))
	res, err := noRedirect.Get(public.URL + "/oauth/authorize?" + url.Values{"client_id": {client}, "redirect_uri": {callback}, "response_type": {"code"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {origin + "/mcp"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	res, err = http.Get(private.URL + strings.TrimPrefix(res.Header.Get("Location"), origin))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	form := url.Values{"decision": {"approve"}}
	for _, m := range regexp.MustCompile(`name="(r|token)" value="([^"]+)"`).FindAllStringSubmatch(string(page), -1) {
		form.Set(m[1], m[2])
	}
	req, _ := http.NewRequest("POST", private.URL+"/oauth/consent", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	res, err = noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	to, _ := url.Parse(res.Header.Get("Location"))
	return decode(http.PostForm(public.URL+"/oauth/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {client},
		"code": {to.Query().Get("code")}, "code_verifier": {verifier}}))["access_token"].(string)
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func TestSignInThenSearch(t *testing.T) {
	const origin = "https://reddit.example.com"
	db, err := oauth.Open(context.Background(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	signIn, err := oauth.New(oauth.Config{PublicURL: origin, DB: db})
	if err != nil {
		t.Fatal(err)
	}
	src := newPullpush(newClient(), newFake(t, reply(200, onePost)).URL)
	public := httptest.NewServer(signIn.PublicHandler(newMCPHandler(src, slog.New(slog.DiscardHandler))))
	private := httptest.NewServer(signIn.PrivateHandler())
	t.Cleanup(public.Close)
	t.Cleanup(private.Close)

	for path, want := range map[string]int{"/healthz": 200, "/mcp": 401, "/mcp/guess": 404, "/oauth/consent": 404, "/": 404} {
		res, err := http.Get(public.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, res.StatusCode, want)
		}
	}
	if _, err := connect(t, public.URL+"/mcp", &http.Client{Transport: bearer("wrong")}); err == nil {
		t.Error("a wrong token connected")
	}
	s, err := connect(t, public.URL+"/mcp", &http.Client{Transport: bearer(signedIn(t, public, private, origin))})
	if err != nil {
		t.Fatal(err)
	}
	if text, isErr := call(t, s, "search_posts", map[string]any{"subreddit": "golang"}); isErr || !strings.Contains(text, "**Hello**") {
		t.Errorf("error=%v %s", isErr, text)
	}
}
