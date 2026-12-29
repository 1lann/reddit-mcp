package oauth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	origin   = "https://reddit.example.com"
	resource = origin + "/mcp"
	callback = "https://claude.ai/api/mcp/auth_callback"
	verifier = "made-up-verifier-made-up-verifier-made-up-verifier"
)

func challenge(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

type env struct {
	t       *testing.T
	s       *Server
	db      *sql.DB
	public  http.Handler
	private http.Handler
	mu      sync.Mutex
	time    time.Time
}

func (e *env) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.time
}
func (e *env) wait(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.time = e.time.Add(d)
}

func setup(t *testing.T) *env {
	t.Helper()
	d, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	e := &env{t: t, db: d, time: time.Now()}
	e.s, err = New(Config{PublicURL: origin, DB: d, Now: e.now})
	if err != nil {
		t.Fatal(err)
	}
	e.public = e.s.PublicHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "secret data") }))
	e.private = e.s.PrivateHandler()
	return e
}

func do(h http.Handler, method, target string, body string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func (e *env) post(path string, form url.Values) *httptest.ResponseRecorder {
	return do(e.public, "POST", path, form.Encode(), "Content-Type", "application/x-www-form-urlencoded")
}

func (e *env) register(uris ...string) string {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": "Claude", "redirect_uris": uris})
	w := do(e.public, "POST", "/oauth/register", string(b), "Content-Type", "application/json")
	var out struct {
		ID string `json:"client_id"`
	}
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 201 || out.ID == "" {
		e.t.Fatalf("register: %d %s", w.Code, w.Body)
	}
	return out.ID
}

func authorizeQuery(client string) url.Values {
	return url.Values{"client_id": {client}, "redirect_uri": {callback}, "response_type": {"code"}, "code_challenge": {challenge(verifier)},
		"code_challenge_method": {"S256"}, "resource": {resource}, "scope": {Scope}, "state": {"st&te"}}
}

// ask returns the address of the approval page.
func (e *env) ask(q url.Values) string {
	e.t.Helper()
	w := do(e.public, "GET", "/oauth/authorize?"+q.Encode(), "")
	to := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(to, origin+"/oauth/consent?r=") {
		e.t.Fatalf("authorize: %d %q %s", w.Code, to, w.Body)
	}
	return strings.TrimPrefix(to, origin)
}

var hidden = regexp.MustCompile(`name="(r|token)" value="([^"]+)"`)

func (e *env) open(page string) url.Values {
	e.t.Helper()
	w := do(e.private, "GET", page, "")
	form := url.Values{}
	for _, m := range hidden.FindAllStringSubmatch(w.Body.String(), -1) {
		form.Set(m[1], m[2])
	}
	if w.Code != 200 || len(form) != 2 {
		e.t.Fatalf("consent: %d %s", w.Code, w.Body)
	}
	return form
}

func (e *env) click(form url.Values, decision string) *httptest.ResponseRecorder {
	form.Set("decision", decision)
	return do(e.private, "POST", "/oauth/consent", form.Encode(), "Content-Type", "application/x-www-form-urlencoded", "Origin", origin)
}

func (e *env) code(client string) string {
	e.t.Helper()
	w := e.click(e.open(e.ask(authorizeQuery(client))), "approve")
	to, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || to.Query().Get("code") == "" {
		e.t.Fatalf("approve: %d %q", w.Code, to)
	}
	return to.Query().Get("code")
}

func codeForm(client, code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {callback}, "resource": {resource}}
}
func refreshForm(client, token string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}, "resource": {resource}}
}

func (e *env) tokens(form url.Values) tokenPair {
	e.t.Helper()
	w := e.post("/oauth/token", form)
	var p tokenPair
	if json.Unmarshal(w.Body.Bytes(), &p); w.Code != 200 || p.AccessToken == "" || p.RefreshToken == "" {
		e.t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	return p
}

func (e *env) refused(form url.Values, want string) {
	e.t.Helper()
	w := e.post("/oauth/token", form)
	var out struct{ Error string }
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != 400 || out.Error != want {
		e.t.Errorf("token: %d %s, want 400 %s", w.Code, w.Body, want)
	}
}

func (e *env) mcp(token string) int {
	return do(e.public, "POST", "/mcp", "{}", "Authorization", "Bearer "+token).Code
}

func (e *env) connect() (client string, p tokenPair) {
	e.t.Helper()
	client = e.register(callback)
	return client, e.tokens(codeForm(client, e.code(client)))
}

func TestFlow(t *testing.T) {
	e := setup(t)
	client, p := e.connect()
	if e.mcp(p.AccessToken) != 200 || p.TokenType != "Bearer" || p.ExpiresIn != 3600 || p.Scope != Scope {
		t.Errorf("tokens do not work: %+v", p)
	}
	if e.mcp(p.RefreshToken) != 401 {
		t.Error("a refresh token gave access")
	}
	e.wait(time.Hour)
	if e.mcp(p.AccessToken) != 401 {
		t.Error("an expired token gave access")
	}
	if next := e.tokens(refreshForm(client, p.RefreshToken)); e.mcp(next.AccessToken) != 200 || next.RefreshToken == p.RefreshToken {
		t.Error("refresh did not give a new pair")
	}
}

func TestUnauthenticated(t *testing.T) {
	e := setup(t)
	want := `Bearer resource_metadata="` + origin + `/.well-known/oauth-protected-resource/mcp", scope="reddit"`
	for _, method := range []string{"GET", "POST", "DELETE"} {
		w := do(e.public, method, "/mcp", "")
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != want {
			t.Errorf("%s: %d %q", method, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	w := do(e.public, "POST", "/mcp", "", "Authorization", "Bearer made-up")
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("made-up token: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	_, p := e.connect()
	if do(e.public, "POST", "/mcp?access_token="+p.AccessToken, "").Code != 401 {
		t.Error("a token in the address gave access")
	}
	if do(e.public, "POST", "/mcp", "", "Authorization", "Bearer "+p.AccessToken, "Origin", "https://evil.example").Code != 403 {
		t.Error("a page of another site could call it")
	}
}

func TestDiscovery(t *testing.T) {
	e := setup(t)
	get := func(path string) map[string]any {
		var m map[string]any
		w := do(e.public, "GET", path, "")
		if json.Unmarshal(w.Body.Bytes(), &m); w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return m
	}
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		m := get(path)
		if m["resource"] != resource || m["authorization_servers"].([]any)[0] != origin {
			t.Errorf("%s: %v", path, m)
		}
	}
	m := get("/.well-known/oauth-authorization-server")
	if m["issuer"] != origin || m["code_challenge_methods_supported"].([]any)[0] != "S256" || m["registration_endpoint"] != origin+"/oauth/register" {
		t.Errorf("server metadata: %v", m)
	}
}

func TestNoPrivatePathOnThePublicPort(t *testing.T) {
	e := setup(t)
	for _, path := range []string{"/oauth/consent", "/oauth/consent?r=x", "/oauth/connections", "/oauth", "/oauth/", "/oauth/authorize/", "/oauth/../oauth/consent", "/oauth/%61uthorize",
		"/oauth/authorize/..%2fconsent", "//oauth/consent", "/mcp/", "/mcp/x", "/MCP", "/api/v1/me", "/api/v1/snapshot", "/api/v1/batches", "/.well-known/", "/.well-known/tmpauth/status", "/.well-known/tmpauth/callback"} {
		for _, method := range []string{"GET", "POST"} {
			if w := do(e.public, method, path, ""); w.Code != 404 || strings.Contains(w.Body.String(), "secret") {
				t.Errorf("%s %s: %d", method, path, w.Code)
			}
		}
	}
	for _, path := range []string{"/mcp", "/oauth/token", "/oauth/authorize", "/healthz"} {
		if do(e.private, "GET", path, "").Code != 404 {
			t.Errorf("%s answers on the private handler of this package", path)
		}
	}
}

func TestRegistration(t *testing.T) {
	e := setup(t)
	reg := func(contentType, body string) int {
		e.wait(time.Minute)
		return do(e.public, "POST", "/oauth/register", body, "Content-Type", contentType).Code
	}
	for uri, want := range map[string]int{
		callback: 201, "https://claude.com/api/mcp/auth_callback": 201, "http://localhost/callback": 201, "http://127.0.0.1:3118/callback": 201,
		"https://claude.ai/api/mcp/auth_callback/": 400, "https://claude.ai/api/mcp/auth_callback?x=1": 400, "https://claude.ai.evil.example/api/mcp/auth_callback": 400,
		"http://claude.ai/api/mcp/auth_callback": 400, "https://evil.example/callback": 400, "http://localhost.evil.example/callback": 400, "http://localhost:80@evil.example/callback": 400,
		"http://localhost/other": 400, "https://localhost/callback": 400, "http://localhost:3118/callback#x": 400, "http://localhost/callback\n": 400, "javascript:alert(1)": 400, "": 400,
	} {
		b, _ := json.Marshal(map[string]any{"redirect_uris": []string{uri}})
		if got := reg("application/json", string(b)); got != want {
			t.Errorf("%q: %d, want %d", uri, got, want)
		}
	}
	if reg("application/json", `{"redirect_uris":["`+callback+`","https://evil.example/"]}`) != 400 || reg("application/json", `{}`) != 400 ||
		reg("application/json", `{`) != 400 || reg("text/plain", `{"redirect_uris":["`+callback+`"]}`) != 400 {
		t.Error("a bad registration was accepted")
	}
	// A confidential client is told that it is a public one.
	w := do(e.public, "POST", "/oauth/register", `{"redirect_uris":["`+callback+`"],"token_endpoint_auth_method":"client_secret_post"}`, "Content-Type", "application/json")
	if !strings.Contains(w.Body.String(), `"token_endpoint_auth_method":"none"`) || strings.Contains(w.Body.String(), "client_secret\"") {
		t.Errorf("registration: %s", w.Body)
	}
}

// The proxy limits each address. The limits here only keep the database small.
func TestLimitsCountOnlyValidRequests(t *testing.T) {
	e := setup(t)
	register := func(body string) int {
		return do(e.public, "POST", "/oauth/register", body, "Content-Type", "application/json").Code
	}
	const good = `{"redirect_uris":["` + callback + `"]}`
	for range 2 * burst {
		register(`{"redirect_uris":["https://evil.example/"]}`)
	}
	client := e.register(callback)
	bad := authorizeQuery(client)
	bad.Del("resource")
	for range 2 * burst {
		do(e.public, "GET", "/oauth/authorize?"+bad.Encode(), "")
	}
	e.ask(authorizeQuery(client))

	for range burst {
		register(good)
		do(e.public, "GET", "/oauth/authorize?"+authorizeQuery(client).Encode(), "")
	}
	if got := register(good); got != 429 {
		t.Errorf("registration: %d", got)
	}
	if got := do(e.public, "GET", "/oauth/authorize?"+authorizeQuery(client).Encode(), "").Code; got != 429 {
		t.Errorf("authorization: %d", got)
	}
	e.wait(time.Second)
	e.register(callback)
	e.ask(authorizeQuery(client))
}

func TestAuthorizeRefuses(t *testing.T) {
	e := setup(t)
	client := e.register(callback, "http://localhost/callback")
	edit := func(name, value string) url.Values {
		q := authorizeQuery(client)
		if q.Set(name, value); value == "" {
			q.Del(name)
		}
		return q
	}
	// Nobody may be sent to an address that was not checked.
	for _, q := range []url.Values{edit("client_id", ""), edit("client_id", "unknown"), edit("redirect_uri", ""), edit("redirect_uri", "https://evil.example/"),
		edit("redirect_uri", "https://claude.com/api/mcp/auth_callback"), edit("redirect_uri", "http://127.0.0.1:99/callback"), edit("redirect_uri", callback+"?x=1")} {
		if w := do(e.public, "GET", "/oauth/authorize?"+q.Encode(), ""); w.Code != 400 || w.Header().Get("Location") != "" {
			t.Errorf("%v: %d %q", q, w.Code, w.Header().Get("Location"))
		}
	}
	if w := do(e.public, "GET", "/oauth/authorize?"+authorizeQuery(client).Encode()+"&state=again", ""); w.Code != 400 || w.Header().Get("Location") != "" {
		t.Error("a repeated parameter was accepted")
	}
	for _, c := range []struct {
		q    url.Values
		want string
	}{
		{edit("response_type", "token"), "unsupported_response_type"}, {edit("code_challenge", ""), "invalid_request"}, {edit("code_challenge_method", "plain"), "invalid_request"},
		{edit("code_challenge_method", ""), "invalid_request"}, {edit("resource", ""), "invalid_target"}, {edit("resource", "https://other.example/mcp"), "invalid_target"},
		{edit("resource", origin), "invalid_target"}, {edit("resource", resource+"/"), "invalid_target"}, {edit("scope", "admin"), "invalid_scope"},
	} {
		w := do(e.public, "GET", "/oauth/authorize?"+c.q.Encode(), "")
		to, _ := url.Parse(w.Header().Get("Location"))
		if got := to.Query(); !strings.HasPrefix(to.String(), callback+"?") || got.Get("error") != c.want || got.Get("state") != "st&te" || got.Get("iss") != origin {
			t.Errorf("%v: %q, want %s", c.q, to, c.want)
		}
	}
	e.ask(edit("scope", ""))
	e.ask(edit("resource", "HTTPS://Reddit.Example.com/mcp"))
	e.ask(edit("redirect_uri", "http://localhost:51234/callback")) // any port
}

func TestConsent(t *testing.T) {
	e := setup(t)
	client := e.register(callback)
	page := e.ask(authorizeQuery(client))
	if len(origin+page) >= 128 {
		t.Errorf("the address has %d characters, and tmpauth needs fewer than 128", len(origin+page))
	}
	w := do(e.private, "GET", page, "")
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "form-action 'self' https://claude.ai;") {
		t.Errorf("CSP: %s", csp)
	}
	for _, text := range []string{"Approve only if you just clicked Connect", callback, "claude.ai"} {
		if !strings.Contains(w.Body.String(), text) {
			t.Errorf("the page does not say %q", text)
		}
	}

	form := e.open(page)
	post := func(form url.Values, header ...string) int {
		return do(e.private, "POST", "/oauth/consent", form.Encode(), append([]string{"Content-Type", "application/x-www-form-urlencoded"}, header...)...).Code
	}
	form.Set("decision", "approve")
	if post(form) != 403 || post(form, "Origin", "https://evil.example") != 403 || post(form, "Origin", "null") != 403 {
		t.Error("a form of another site was accepted")
	}
	if w := e.click(url.Values{"r": form["r"], "token": {"guess"}}, "approve"); w.Code != 400 {
		t.Errorf("a wrong form token: %d", w.Code)
	}
	newer := e.open(page)
	if w := e.click(form, "approve"); w.Code != 400 {
		t.Errorf("the token of an older form: %d", w.Code)
	}
	if w := e.click(newer, "maybe"); w.Code != 400 {
		t.Errorf("neither approve nor deny: %d", w.Code)
	}
	w = e.click(newer, "approve")
	if to, _ := url.Parse(w.Header().Get("Location")); to.Query().Get("state") != "st&te" || to.Query().Get("iss") != origin || to.Query().Get("code") == "" {
		t.Errorf("approve: %q", to)
	}
	if w := e.click(newer, "approve"); w.Code != 400 {
		t.Errorf("a form was used twice: %d", w.Code)
	}
	if do(e.private, "GET", page, "").Code != 404 {
		t.Error("the page is still there after the answer")
	}
	// Approved before, and still a click is needed.
	if w := do(e.private, "GET", e.ask(authorizeQuery(client)), ""); w.Code != 200 {
		t.Errorf("second time: %d", w.Code)
	}

	w = e.click(e.open(e.ask(authorizeQuery(client))), "deny")
	if to, _ := url.Parse(w.Header().Get("Location")); to.Query().Get("error") != "access_denied" || to.Query().Has("code") {
		t.Errorf("deny: %q", to)
	}

	late := e.ask(authorizeQuery(client))
	form = e.open(late)
	e.wait(10 * time.Minute)
	if e.click(form, "approve").Code != 400 || do(e.private, "GET", late, "").Code != 404 {
		t.Error("a request lived for 10 minutes")
	}
}

func TestConsentShowsForeignTextAsText(t *testing.T) {
	e := setup(t)
	w := do(e.public, "POST", "/oauth/register", `{"client_name":"<script>x</script>","redirect_uris":["http://localhost/callback"]}`, "Content-Type", "application/json")
	var c struct {
		ID string `json:"client_id"`
	}
	json.Unmarshal(w.Body.Bytes(), &c)
	q := authorizeQuery(c.ID)
	q.Set("redirect_uri", "http://localhost:4000/callback")
	body := do(e.private, "GET", e.ask(q), "").Body.String()
	if strings.Contains(body, "<script>") || !strings.Contains(body, "on the computer you are using now") || !strings.Contains(body, "localhost:4000") {
		t.Error(body)
	}
}

// Nothing in a request may say who is asking: only tmpauth in front decides.
func TestIdentityHeadersMeanNothing(t *testing.T) {
	e := setup(t)
	for _, h := range []string{"X-Forwarded-User", "X-Tmpauth-User", "Remote-User", "X-Tmpauth-Id"} {
		if do(e.public, "POST", "/mcp", "", h, "somebody").Code != 401 || do(e.public, "GET", "/oauth/consent", "", h, "somebody").Code != 404 {
			t.Errorf("%s changed the answer", h)
		}
	}
}

func TestCodeRefuses(t *testing.T) {
	for name, edit := range map[string]func(url.Values){
		"wrong verifier":  func(f url.Values) { f.Set("code_verifier", "x") },
		"no verifier":     func(f url.Values) { f.Del("code_verifier") },
		"wrong redirect":  func(f url.Values) { f.Set("redirect_uri", "http://localhost/callback") },
		"unknown code":    func(f url.Values) { f.Set("code", "x") },
		"another client":  func(f url.Values) { f.Set("client_id", "x") },
		"wrong resource":  func(f url.Values) { f.Set("resource", "https://other.example/mcp") },
		"empty resource":  func(f url.Values) { f.Set("resource", "") },
		"no client":       func(f url.Values) { f.Del("client_id") },
		"wrong grant":     func(f url.Values) { f.Set("grant_type", "password") },
		"repeated client": func(f url.Values) { f.Add("client_id", "x") },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			client := e.register(callback)
			form := codeForm(client, e.code(client))
			edit(form)
			want := map[string]string{"wrong resource": "invalid_target", "empty resource": "invalid_target", "no client": "invalid_request", "wrong grant": "unsupported_grant_type", "repeated client": "invalid_request"}[name]
			if want == "" {
				want = "invalid_grant"
			}
			e.refused(form, want)
		})
	}
	t.Run("expired after 60 seconds", func(t *testing.T) {
		e := setup(t)
		client := e.register(callback)
		early, late := e.code(client), e.code(client)
		e.wait(59 * time.Second)
		e.tokens(codeForm(client, early))
		e.wait(time.Second)
		e.refused(codeForm(client, late), "invalid_grant")
	})
	t.Run("a failed attempt uses the code up", func(t *testing.T) {
		e := setup(t)
		client := e.register(callback)
		code := e.code(client)
		bad := codeForm(client, code)
		bad.Set("code_verifier", "x")
		e.refused(bad, "invalid_grant")
		e.refused(codeForm(client, code), "invalid_grant")
	})
	t.Run("JSON is not accepted", func(t *testing.T) {
		e := setup(t)
		if w := do(e.public, "POST", "/oauth/token", "{}", "Content-Type", "application/json"); w.Code != 400 {
			t.Errorf("%d", w.Code)
		}
	})
}

func TestReusedCodeEndsTheConnection(t *testing.T) {
	e := setup(t)
	client := e.register(callback)
	code := e.code(client)
	p := e.tokens(codeForm(client, code))
	e.refused(codeForm(client, code), "invalid_grant")
	if e.mcp(p.AccessToken) != 401 {
		t.Error("the tokens of a reused code still work")
	}
	e.refused(refreshForm(client, p.RefreshToken), "invalid_grant")
}

func TestRefreshRetry(t *testing.T) {
	t.Run("within 60 seconds", func(t *testing.T) {
		e := setup(t)
		client, p := e.connect()
		first := e.tokens(refreshForm(client, p.RefreshToken))
		e.wait(59 * time.Second)
		again := e.tokens(refreshForm(client, p.RefreshToken))
		if again.AccessToken != first.AccessToken || again.RefreshToken != first.RefreshToken || again.ExpiresIn != 3600-59 {
			t.Errorf("got %+v, want the pair %+v", again, first)
		}
		if e.mcp(again.AccessToken) != 200 {
			t.Error("the repeated pair does not work")
		}
		e.tokens(refreshForm(client, again.RefreshToken))
	})
	t.Run("after 60 seconds", func(t *testing.T) {
		e := setup(t)
		client, p := e.connect()
		next := e.tokens(refreshForm(client, p.RefreshToken))
		e.wait(60 * time.Second)
		e.refused(refreshForm(client, p.RefreshToken), "invalid_grant")
		if e.mcp(next.AccessToken) != 401 {
			t.Error("the connection survived the return of a used token")
		}
		e.refused(refreshForm(client, next.RefreshToken), "invalid_grant")
	})
	t.Run("at the same time", func(t *testing.T) {
		e := setup(t)
		client, p := e.connect()
		got := make([]string, 8)
		var wg sync.WaitGroup
		for i := range got {
			wg.Go(func() { got[i] = e.post("/oauth/token", refreshForm(client, p.RefreshToken)).Body.String() })
		}
		wg.Wait()
		for _, x := range got {
			if x != got[0] || !strings.Contains(x, "access_token") {
				t.Fatalf("different answers: %s and %s", got[0], x)
			}
		}
	})
	t.Run("after the salt was cleaned up", func(t *testing.T) {
		e := setup(t)
		client, p := e.connect()
		e.tokens(refreshForm(client, p.RefreshToken))
		e.wait(retryWindow)
		if err := e.s.Cleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
		var n int
		if e.db.QueryRow(`SELECT count(*) FROM oauth_tokens WHERE salt IS NOT NULL`).Scan(&n); n != 0 {
			t.Error("the salt is still there")
		}
		e.refused(refreshForm(client, p.RefreshToken), "invalid_grant")
	})
}

func TestRefreshRefuses(t *testing.T) {
	e := setup(t)
	client, p := e.connect()
	wrong := refreshForm(client, p.RefreshToken)
	wrong.Set("resource", "https://other.example/mcp")
	e.refused(wrong, "invalid_target")
	e.refused(refreshForm("other", p.RefreshToken), "invalid_grant")
	e.refused(refreshForm(client, p.AccessToken), "invalid_grant")
	e.refused(refreshForm(client, "made-up"), "invalid_grant")
	// None of that used the token up. Not every client repeats the resource.
	plain := refreshForm(client, p.RefreshToken)
	plain.Del("resource")
	next := e.tokens(plain)
	e.wait(refreshTTL)
	e.refused(refreshForm(client, next.RefreshToken), "invalid_grant")
}

func TestTokenOfAnotherAddress(t *testing.T) {
	e := setup(t)
	client, p := e.connect()
	moved, err := New(Config{PublicURL: "https://new.example.com", DB: e.db, Now: e.now})
	if err != nil {
		t.Fatal(err)
	}
	h := moved.PublicHandler(http.NotFoundHandler())
	if w := do(h, "POST", "/mcp", "", "Authorization", "Bearer "+p.AccessToken); w.Code != 401 {
		t.Errorf("access: %d", w.Code)
	}
	form := refreshForm(client, p.RefreshToken)
	form.Del("resource")
	if w := do(h, "POST", "/oauth/token", form.Encode(), "Content-Type", "application/x-www-form-urlencoded"); w.Code != 400 {
		t.Errorf("refresh: %d", w.Code)
	}
}

func TestRevocation(t *testing.T) {
	for name, pick := range map[string]func(tokenPair) string{"access token": func(p tokenPair) string { return p.AccessToken }, "refresh token": func(p tokenPair) string { return p.RefreshToken }} {
		t.Run("by "+name, func(t *testing.T) {
			e := setup(t)
			client, p := e.connect()
			_, other := e.connect()
			if w := e.post("/oauth/revoke", url.Values{"token": {pick(p)}, "client_id": {"another"}}); w.Code != 200 || e.mcp(p.AccessToken) != 200 {
				t.Error("another client could revoke the token")
			}
			if w := e.post("/oauth/revoke", url.Values{"token": {pick(p)}, "client_id": {client}}); w.Code != 200 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if e.mcp(p.AccessToken) != 401 || e.mcp(other.AccessToken) != 200 {
				t.Error("the wrong connection ended")
			}
			e.refused(refreshForm(client, p.RefreshToken), "invalid_grant")
			if w := e.post("/oauth/revoke", url.Values{"token": {"made-up"}}); w.Code != 200 {
				t.Errorf("unknown token: %d", w.Code)
			}
		})
	}
	t.Run("by the user", func(t *testing.T) {
		e := setup(t)
		_, p := e.connect()
		body := do(e.private, "GET", "/oauth/connections", "").Body.String()
		id := regexp.MustCompile(`name="id" value="([^"]+)"`).FindStringSubmatch(body)
		if id == nil || !strings.Contains(body, "claude.ai") {
			t.Fatal(body)
		}
		form := url.Values{"id": {id[1]}}.Encode()
		if do(e.private, "POST", "/oauth/connections", form, "Content-Type", "application/x-www-form-urlencoded", "Origin", "https://evil.example").Code != 403 || e.mcp(p.AccessToken) != 200 {
			t.Error("another site could revoke")
		}
		do(e.private, "POST", "/oauth/connections", form, "Content-Type", "application/x-www-form-urlencoded", "Origin", origin)
		if e.mcp(p.AccessToken) != 401 {
			t.Error("the token still works")
		}
	})
}

func TestCleanup(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	clients := func() (n int) {
		if err := e.s.Cleanup(ctx); err != nil {
			t.Fatal(err)
		}
		e.db.QueryRow(`SELECT count(*) FROM oauth_clients`).Scan(&n)
		return n
	}
	e.connect()
	idle := e.register(callback)
	e.wait(24*time.Hour - time.Second)
	if clients() != 2 {
		t.Error("a client was deleted before 24 hours")
	}
	page := e.ask(authorizeQuery(idle))
	e.wait(2 * time.Second)
	if clients() != 2 {
		t.Error("a client was deleted while its request was waiting")
	}
	e.open(page)
	e.wait(requestTTL)
	if clients() != 1 {
		t.Error("a client without a token was kept, or one with a token deleted")
	}
	e.wait(refreshTTL)
	if clients() != 0 {
		t.Error("a client whose tokens have expired was kept")
	}
}

func TestOnlyHashesAreStored(t *testing.T) {
	e := setup(t)
	client := e.register(callback)
	page := e.ask(authorizeQuery(client))
	secrets := []string{strings.TrimPrefix(page, "/oauth/consent?r=")}
	form := e.open(page)
	secrets = append(secrets, form.Get("token"))
	dump := func() string {
		var all strings.Builder
		for _, table := range []string{"oauth_clients", "oauth_requests", "oauth_grants", "oauth_codes", "oauth_tokens"} {
			rows, err := e.db.Query(`SELECT * FROM ` + table)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				row := make([]any, len(cols))
				for i := range row {
					row[i] = new([]byte)
				}
				if err := rows.Scan(row...); err != nil {
					t.Fatal(err)
				}
				for _, v := range row {
					all.Write(*v.(*[]byte))
					all.WriteString("\n")
				}
			}
			rows.Close()
		}
		return all.String()
	}
	before := dump()
	to, _ := url.Parse(e.click(form, "approve").Header().Get("Location"))
	p := e.tokens(codeForm(client, to.Query().Get("code")))
	next := e.tokens(refreshForm(client, p.RefreshToken))
	secrets = append(secrets, to.Query().Get("code"), p.AccessToken, p.RefreshToken, next.AccessToken, next.RefreshToken)
	after := before + dump()
	if !strings.Contains(after, client) {
		t.Fatal("the dump is empty")
	}
	for i, x := range secrets {
		raw, _ := base64.RawURLEncoding.DecodeString(x)
		if x == "" || strings.Contains(after, x) || strings.Contains(after, string(raw)) {
			t.Errorf("secret %d is in the database", i)
		}
	}
}

func TestPublicURL(t *testing.T) {
	e := setup(t)
	for u, ok := range map[string]bool{origin: true, origin + "/": true, "http://localhost:8080": true, "http://example.com": false, origin + "/x": false, "example.com": false, "": false, origin + "?x": false} {
		if _, err := New(Config{PublicURL: u, DB: e.db}); (err == nil) != ok {
			t.Errorf("%q: %v", u, err)
		}
	}
}

func TestHealthz(t *testing.T) {
	e := setup(t)
	if w := do(e.public, "GET", "/healthz", ""); w.Code != 200 || w.Body.String() != "ok" {
		t.Errorf("%d %q", w.Code, w.Body)
	}
}
