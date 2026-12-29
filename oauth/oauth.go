// Package oauth is the small OAuth server that signs Claude in. It supports one flow: dynamic registration of public clients, and
// authorization codes with PKCE, with refresh tokens that rotate.
//
// PublicHandler is for the public listener. PrivateHandler has the approval
// page and must only be reachable through tmpauth, which decides who may
// approve. No header is read to find out who somebody is.
package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	Scope = "reddit"

	requestTTL  = 10 * time.Minute
	codeTTL     = 60 * time.Second
	accessTTL   = time.Hour
	refreshTTL  = 90 * 24 * time.Hour // since the last refresh
	retryWindow = 60 * time.Second    // in which a used refresh token gives the same pair again
	clientTTL   = 24 * time.Hour      // of a client without a token
	maxBody     = 64 << 10

	// For registrations and for authorizations. The proxy has a lower limit for
	// each address (in the proxy), so that a stranger cannot use these up.
	burst     = 200
	perSecond = 2
)

type Config struct {
	// PublicURL is the origin that is entered in Claude, without a path. The MCP server is at /mcp below it.
	PublicURL string
	DB        *sql.DB
	Now       func() time.Time
	Logger    *slog.Logger
}

type Server struct {
	issuer   string
	resource string
	db       *sql.DB
	now      func() time.Time
	log      *slog.Logger

	// There is one replica, so this is enough to make each token operation one step.
	mu sync.Mutex

	registrations *rate.Limiter
	authorizing   *rate.Limiter
}

func New(c Config) (*Server, error) {
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || strings.TrimSuffix(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("oauth: public URL %q has to be an origin such as https://example.com", c.PublicURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("oauth: public URL %q has to use https", c.PublicURL)
	}
	if c.DB == nil {
		return nil, errors.New("oauth: no database")
	}
	issuer := u.Scheme + "://" + strings.ToLower(u.Host)
	s := &Server{
		issuer: issuer, resource: issuer + "/mcp", db: c.DB, log: c.Logger,
		registrations: rate.NewLimiter(perSecond, burst),
		authorizing:   rate.NewLimiter(perSecond, burst),
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	// As exact as what the database keeps, so that the two compare well.
	s.now = func() time.Time { return c.Now().Truncate(time.Millisecond) }
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

func isLoopback(host string) bool { return host == "localhost" || host == "127.0.0.1" }

// random gives n random bytes as text.
func random(n int) string {
	b := make([]byte, n)
	rand.Read(b) //nolint:errcheck // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// hash is enough without a salt or a slow function, because only long random values are hashed.
func hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// derive computes a successor of a refresh token. Nobody can do so with the
// database alone, nor with the old token alone.
func derive(refresh string, salt []byte, kind string) string {
	m := hmac.New(sha256.New, []byte(refresh))
	m.Write([]byte(kind))
	m.Write(salt)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) inTx(ctx context.Context, f func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // does nothing after a commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Cleanup deletes what has expired, and clients that have no token after 24
// hours. Run it about once an hour. It also runs before each registration.
func (s *Server) Cleanup(ctx context.Context) error {
	now := s.now()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			text   string
			before time.Time
		}{
			{`DELETE FROM oauth_requests WHERE expires_at <= ?`, now},
			{`DELETE FROM oauth_codes WHERE expires_at <= ?`, now.Add(-24 * time.Hour)},
			{`DELETE FROM oauth_tokens WHERE expires_at <= ?`, now},
			{`UPDATE oauth_tokens SET salt = NULL WHERE salt IS NOT NULL AND rotated_at <= ?`, now.Add(-retryWindow)},
			{`DELETE FROM oauth_grants WHERE created_at <= ? AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.grant_id = oauth_grants.id)`, now.Add(-codeTTL)},
			{`DELETE FROM oauth_clients WHERE created_at <= ? AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = oauth_clients.id)
				AND NOT EXISTS (SELECT 1 FROM oauth_requests r WHERE r.client_id = oauth_clients.id)`, now.Add(-clientTTL)},
		} {
			if _, err := tx.ExecContext(ctx, q.text, q.before.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}

// revoke ends a connection. Its tokens stop working at once.
func revoke(ctx context.Context, tx *sql.Tx, grantID string) error {
	// Not left to ON DELETE CASCADE, which does nothing on a connection without foreign keys.
	for _, q := range []string{`DELETE FROM oauth_tokens WHERE grant_id = ?`, `DELETE FROM oauth_codes WHERE grant_id = ?`, `DELETE FROM oauth_grants WHERE id = ?`} {
		if _, err := tx.ExecContext(ctx, q, grantID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "OAuth request failed", "path", r.URL.Path, "error", err)
	writeError(w, http.StatusInternalServerError, "server_error", "")
}
