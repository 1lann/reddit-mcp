package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// The addresses that Claude may send the user back to. Those on the own computer
// are for Claude Code, which uses any port.
var (
	hostedRedirects = []string{"https://claude.ai/api/mcp/auth_callback", "https://claude.com/api/mcp/auth_callback"}
	localRedirect   = regexp.MustCompile(`^http://(localhost|127\.0\.0\.1)(:[0-9]{1,5})?/callback$`)
)

func allowedRedirect(uri string) bool {
	return slices.Contains(hostedRedirects, uri) || localRedirect.MatchString(uri)
}

// sameRedirect compares with a registered address, without the port on the own computer.
func sameRedirect(registered, uri string) bool {
	a, b := localRedirect.FindStringSubmatch(registered), localRedirect.FindStringSubmatch(uri)
	return registered == uri || (a != nil && b != nil && a[1] == b[1])
}

// PublicHandler serves everything that may be reached without tmpauth, and
// nothing else: discovery, the OAuth endpoints, mcp at /mcp behind a token, and
// /healthz.
func (s *Server) PublicHandler(mcp http.Handler) http.Handler {
	routes := map[string]http.Handler{
		"/healthz":         http.HandlerFunc(healthz),
		"/mcp":             s.protect(mcp),
		"/oauth/authorize": http.HandlerFunc(s.authorize),
		"/oauth/register":  endpoint(s.register),
		"/oauth/token":     endpoint(s.token),
		"/oauth/revoke":    endpoint(s.revokeToken),

		"/.well-known/oauth-protected-resource":     s.resourceMetadata(),
		"/.well-known/oauth-protected-resource/mcp": s.resourceMetadata(),
		"/.well-known/oauth-authorization-server":   s.serverMetadata(),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Compared as sent. A router would clean the path first, or redirect.
		h, ok := routes[r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		h.ServeHTTP(w, r)
	})
}

// healthz says only that the process serves. It does not depend on the data sources.
func healthz(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) } //nolint:errcheck // the client is gone

// ---- Discovery ----

func (s *Server) resourceMetadata() http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: s.resource, AuthorizationServers: []string{s.issuer}, ScopesSupported: []string{Scope},
		BearerMethodsSupported: []string{"header"}, ResourceName: "Reddit Archive",
	})
}

func (s *Server) serverMetadata() http.Handler {
	meta := map[string]any{
		"issuer":                                         s.issuer,
		"authorization_endpoint":                         s.issuer + "/oauth/authorize",
		"token_endpoint":                                 s.issuer + "/oauth/token",
		"registration_endpoint":                          s.issuer + "/oauth/register",
		"revocation_endpoint":                            s.issuer + "/oauth/revoke",
		"scopes_supported":                               []string{Scope},
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, meta)
	})
}

// ---- Replies ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck // the client is gone
}

func writeError(w http.ResponseWriter, status int, code, description string) {
	body := map[string]string{"error": code}
	if description != "" {
		body["error_description"] = description
	}
	writeJSON(w, status, body)
}

// oauthError is a refusal that the client is told about.
type oauthError struct{ code, description string }

func (e *oauthError) Error() string { return e.code + ": " + e.description }

func refuse(code, description string) error { return &oauthError{code, description} }

// endpoint is for POST requests of clients. There are no cookies here, so
// pages of any origin may call it, as MCP Inspector does.
func endpoint(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodPost:
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			h(w, r)
		case http.MethodOptions:
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, MCP-Protocol-Version")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Allow", "POST, OPTIONS")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request", "Use POST.")
		}
	})
}

// form reads the parameters of a POST body. None may be repeated.
func form(r *http.Request) (url.Values, error) {
	if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/x-www-form-urlencoded" {
		return nil, refuse("invalid_request", "Use application/x-www-form-urlencoded.")
	}
	if err := r.ParseForm(); err != nil {
		return nil, refuse("invalid_request", "The form could not be read.")
	}
	for name, values := range r.PostForm {
		if len(values) > 1 {
			return nil, refuse("invalid_request", "Repeated parameter: "+name)
		}
	}
	return r.PostForm, nil
}

// ---- Registration ----

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/json" {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "Use application/json.")
		return
	}
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "The JSON could not be read.")
		return
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > 10 || slices.ContainsFunc(in.RedirectURIs, func(u string) bool { return !allowedRedirect(u) }) {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri", "Only the callback addresses of Claude are allowed.")
		return
	}
	if !s.registrations.AllowN(s.now(), 1) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many registrations. Try again in a minute.")
		return
	}
	name := []rune(strings.Join(strings.Fields(in.ClientName), " "))
	name = name[:min(len(name), 100)]
	if err := s.Cleanup(r.Context()); err != nil {
		s.fail(w, r, err)
		return
	}
	id, now := random(16), s.now()
	uris, _ := json.Marshal(in.RedirectURIs)
	err := s.inTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(), `INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES (?, ?, ?, ?)`, id, string(name), string(uris), now.UnixMilli())
		return err
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Whatever else was asked for, this is what the client gets (RFC 7591, section 3.2.1).
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_id_issued_at": now.Unix(), "client_name": string(name), "redirect_uris": in.RedirectURIs,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "scope": Scope,
	})
}

// ---- Authorization ----

var challengeForm = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (s *Server) sameResource(uri string) bool {
	// The scheme and the host may be written in any case, the path may not.
	u, err := url.Parse(uri)
	return err == nil && !strings.Contains(uri, "#") && u.RawQuery == "" && !u.ForceQuery && u.User == nil &&
		strings.ToLower(u.Scheme)+"://"+strings.ToLower(u.Host)+u.EscapedPath() == s.resource
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	repeated := false
	for _, v := range q {
		repeated = repeated || len(v) > 1
	}
	if err != nil || repeated {
		problemPage(w, http.StatusBadRequest, "The link is not valid.")
		return
	}
	// Until both of these are known to be good, nobody is sent anywhere.
	var uris string
	err = s.db.QueryRowContext(r.Context(), `SELECT redirect_uris FROM oauth_clients WHERE id = ?`, q.Get("client_id")).Scan(&uris)
	if errors.Is(err, sql.ErrNoRows) {
		problemPage(w, http.StatusBadRequest, "This client is not registered, or was removed because it was not used. Remove Reddit Archive in Claude and add it again.")
		return
	} else if err != nil {
		s.log.ErrorContext(r.Context(), "OAuth request failed", "path", r.URL.Path, "error", err)
		problemPage(w, http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	redirect := q.Get("redirect_uri")
	var registered []string
	if json.Unmarshal([]byte(uris), &registered) != nil || !allowedRedirect(redirect) ||
		!slices.ContainsFunc(registered, func(u string) bool { return sameRedirect(u, redirect) }) {
		problemPage(w, http.StatusBadRequest, "The address to return to is not allowed.")
		return
	}

	state, code, description := q.Get("state"), "", ""
	scopes := strings.Fields(q.Get("scope"))
	switch {
	case q.Get("response_type") != "code":
		code, description = "unsupported_response_type", "Only code is supported."
	case q.Get("code_challenge_method") != "S256" || !challengeForm.MatchString(q.Get("code_challenge")):
		code, description = "invalid_request", "PKCE with S256 is required."
	case !s.sameResource(q.Get("resource")):
		code, description = "invalid_target", "resource has to be "+s.resource
	case len(scopes) > 0 && !slices.Contains(scopes, Scope):
		code, description = "invalid_scope", "The only scope is "+Scope
	case len(state) > 4096:
		state, code, description = "", "invalid_request", "state is too long."
	}
	if code != "" {
		s.sendBack(w, r, redirect, url.Values{"error": {code}, "error_description": {description}}, state)
		return
	}
	if !s.authorizing.AllowN(s.now(), 1) {
		http.Error(w, "Too many requests. Try again in a minute.", http.StatusTooManyRequests)
		return
	}
	id := random(16)
	err = s.inTx(r.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.Context(), `INSERT INTO oauth_requests (id_hash, client_id, redirect_uri, state, code_challenge, resource, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			hash(id), q.Get("client_id"), redirect, state, q.Get("code_challenge"), s.resource, s.now().Add(requestTTL).UnixMilli())
		return err
	})
	if err != nil {
		s.log.ErrorContext(r.Context(), "OAuth request failed", "path", r.URL.Path, "error", err)
		s.sendBack(w, r, redirect, url.Values{"error": {"server_error"}}, state)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Short, because tmpauth keeps longer addresses only in memory (section 10).
	http.Redirect(w, r, s.issuer+"/oauth/consent?r="+id, http.StatusFound)
}

// sendBack returns to the client. The caller has checked the address.
func (s *Server) sendBack(w http.ResponseWriter, r *http.Request, redirect string, values url.Values, state string) {
	if state != "" {
		values.Set("state", state)
	}
	values.Set("iss", s.issuer)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, redirect+"?"+values.Encode(), http.StatusSeeOther)
}

// ---- Tokens ----

type tokenPair struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	in, err := form(r)
	var pair *tokenPair
	if err == nil {
		switch {
		case in.Get("client_id") == "":
			err = refuse("invalid_request", "client_id is missing.")
		case in.Has("resource") && !s.sameResource(in.Get("resource")):
			err = refuse("invalid_target", "resource has to be "+s.resource)
		case in.Get("grant_type") == "authorization_code":
			pair, err = s.exchange(r.Context(), in)
		case in.Get("grant_type") == "refresh_token":
			pair, err = s.refresh(r.Context(), in)
		default:
			err = refuse("unsupported_grant_type", "")
		}
	}
	var bad *oauthError
	switch {
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, bad.code, bad.description)
	case err != nil:
		s.fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, pair)
	}
}

// exchange turns a code into the first pair of tokens. Any use of a code uses
// it up, and a second use ends the connection that came from it.
func (s *Server) exchange(ctx context.Context, in url.Values) (*tokenPair, error) {
	now := s.now()
	var pair *tokenPair
	var refused error
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var grant, challenge, client, redirect, resource string
		var expires int64
		var used sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT c.grant_id, c.code_challenge, c.expires_at, c.used_at, g.client_id, g.redirect_uri, g.resource
			FROM oauth_codes c JOIN oauth_grants g ON g.id = c.grant_id WHERE c.code_hash = ?`, hash(in.Get("code"))).
			Scan(&grant, &challenge, &expires, &used, &client, &redirect, &resource)
		if errors.Is(err, sql.ErrNoRows) {
			refused = refuse("invalid_grant", "The code is not valid.")
			return nil
		} else if err != nil {
			return err
		}
		if used.Valid {
			s.log.WarnContext(ctx, "An OAuth code came back after it was used. The connection was revoked.", "grant", grant)
			refused = refuse("invalid_grant", "The code was used before.")
			return revoke(ctx, tx, grant)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at = ? WHERE code_hash = ?`, now.UnixMilli(), hash(in.Get("code"))); err != nil {
			return err
		}
		verifier := sha256.Sum256([]byte(in.Get("code_verifier")))
		switch {
		case now.UnixMilli() >= expires:
			refused = refuse("invalid_grant", "The code has expired.")
		case client != in.Get("client_id"):
			refused = refuse("invalid_grant", "The code belongs to another client.")
		case in.Has("redirect_uri") && in.Get("redirect_uri") != redirect:
			refused = refuse("invalid_grant", "redirect_uri is not the one that the code was made for.")
		case subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(verifier[:])), []byte(challenge)) != 1:
			refused = refuse("invalid_grant", "code_verifier does not match.")
		case resource != s.resource:
			refused = refuse("invalid_target", "The code was made for another address.")
		}
		if refused != nil {
			return nil
		}
		pair, err = s.issue(ctx, tx, grant, random(32), random(32), now)
		return err
	})
	return pair, errors.Join(err, refused)
}

func (s *Server) issue(ctx context.Context, tx *sql.Tx, grant, access, refresh string, now time.Time) (*tokenPair, error) {
	for _, t := range []struct {
		token, kind string
		ttl         time.Duration
	}{{access, "access", accessTTL}, {refresh, "refresh", refreshTTL}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_tokens (token_hash, grant_id, kind, expires_at) VALUES (?, ?, ?, ?)`,
			hash(t.token), grant, t.kind, now.Add(t.ttl).UnixMilli()); err != nil {
			return nil, err
		}
	}
	return &tokenPair{access, "Bearer", int64(accessTTL / time.Second), refresh, Scope}, nil
}

// refresh replaces a refresh token. For 60 seconds the old one gives the same
// pair again, because the first reply may have been lost. After that, its use
// means that somebody has a copy, and the connection ends.
func (s *Server) refresh(ctx context.Context, in url.Values) (*tokenPair, error) {
	now, old := s.now(), in.Get("refresh_token")
	var pair *tokenPair
	var refused error
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var grant, client, resource string
		var expires int64
		var rotated sql.NullInt64
		var salt []byte
		err := tx.QueryRowContext(ctx, `SELECT t.grant_id, t.expires_at, t.rotated_at, t.salt, g.client_id, g.resource
			FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ? AND t.kind = 'refresh'`, hash(old)).
			Scan(&grant, &expires, &rotated, &salt, &client, &resource)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			refused = refuse("invalid_grant", "The refresh token is not valid.")
			return nil
		case err != nil:
			return err
		case client != in.Get("client_id"):
			refused = refuse("invalid_grant", "The refresh token belongs to another client.")
			return nil
		case resource != s.resource:
			refused = refuse("invalid_target", "The refresh token was made for another address.")
			return nil
		case now.UnixMilli() >= expires:
			refused = refuse("invalid_grant", "The refresh token has expired.")
			return nil
		}
		if rotated.Valid {
			since := now.Sub(time.UnixMilli(rotated.Int64))
			if since < retryWindow && salt != nil {
				pair = &tokenPair{derive(old, salt, "access"), "Bearer", int64((accessTTL - max(since, 0)) / time.Second), derive(old, salt, "refresh"), Scope}
				return nil
			}
			s.log.WarnContext(ctx, "A used OAuth refresh token came back. The connection was revoked.", "grant", grant)
			refused = refuse("invalid_grant", "The refresh token was used before.")
			return revoke(ctx, tx, grant)
		}
		salt = hash(random(32))
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET rotated_at = ?, salt = ? WHERE token_hash = ?`, now.UnixMilli(), salt, hash(old)); err != nil {
			return err
		}
		pair, err = s.issue(ctx, tx, grant, derive(old, salt, "access"), derive(old, salt, "refresh"), now)
		return err
	})
	return pair, errors.Join(err, refused)
}

// revokeToken ends the connection that the token belongs to (RFC 7009). It
// says nothing about whether there was one.
func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	in, err := form(r)
	var bad *oauthError
	if errors.As(err, &bad) {
		writeError(w, http.StatusBadRequest, bad.code, bad.description)
		return
	}
	if in.Get("token") == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "token is missing.")
		return
	}
	err = s.inTx(r.Context(), func(tx *sql.Tx) error {
		var grant, client string
		err := tx.QueryRowContext(r.Context(), `SELECT g.id, g.client_id FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ?`, hash(in.Get("token"))).Scan(&grant, &client)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && in.Has("client_id") && in.Get("client_id") != client) {
			return nil
		} else if err != nil {
			return err
		}
		return revoke(r.Context(), tx, grant)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// ---- Access ----

// protect lets a request pass only with a live access token made for this server.
// Claude calls from its servers, so a request that a web page of another site
// makes is refused before that.
func (s *Server) protect(h http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(auth.RequireBearerToken(s.verify, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: s.issuer + "/.well-known/oauth-protected-resource/mcp", Scopes: []string{Scope},
	})(h))
}

func (s *Server) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	var grant, resource string
	var expires int64
	var used sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT g.id, g.resource, g.last_used_at, t.expires_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ? AND t.kind = 'access'`, hash(token)).
		Scan(&grant, &resource, &used, &expires)
	now := s.now()
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (resource != s.resource || now.UnixMilli() >= expires)) {
		return nil, auth.ErrInvalidToken
	} else if err != nil {
		s.log.ErrorContext(ctx, "An access token could not be checked", "error", err)
		return nil, errors.New("server error")
	}
	if now.Sub(time.UnixMilli(used.Int64)) > 5*time.Minute {
		// Only for the list of connections, so a failure does not matter.
		if _, err := s.db.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, now.UnixMilli(), grant); err != nil {
			s.log.WarnContext(ctx, "The last use of a connection was not saved", "error", err)
		}
	}
	return &auth.TokenInfo{Scopes: []string{Scope}, Expiration: time.UnixMilli(expires), UserID: grant}, nil
}
