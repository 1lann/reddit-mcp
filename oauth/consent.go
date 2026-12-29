package oauth

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"
)

var pages = template.Must(template.New("").Parse(`
{{define "top"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.}} – Reddit Archive</title>
<style>
:root{color-scheme:light dark}
body{font:16px/1.5 system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem}
dt{opacity:.7}dd{margin:0 0 .75rem;overflow-wrap:anywhere}
button{font:inherit;padding:.5rem 1.25rem;margin-right:.5rem}
.warn{border-left:4px solid #c60;padding-left:.75rem}
</style></head><body><main><h1>{{.}}</h1>{{end}}
{{define "bottom"}}</main></body></html>{{end}}

{{define "problem"}}{{template "top" "Could not connect"}}<p>{{.}}</p>{{template "bottom"}}{{end}}

{{define "consent"}}{{template "top" "Connect to Reddit Archive?"}}
<p class="warn"><strong>Approve only if you just clicked Connect.</strong> Otherwise somebody else may have sent you this link.</p>
<p>This lets the app search archived Reddit posts and comments through this server. It cannot change anything.</p>
<dl>
<dt>You will be sent back to</dt><dd><strong>{{.Host}}</strong><br><code>{{.Redirect}}</code></dd>
<dt>The app calls itself</dt><dd>{{with .Client}}{{.}}{{else}}(no name){{end}}</dd>
</dl>
{{if .Local}}<p class="warn">That is a program on the computer you are using now, such as Claude Code. Any program there could be asking.</p>{{end}}
<form method="post" action="/oauth/consent">
<input type="hidden" name="r" value="{{.ID}}"><input type="hidden" name="token" value="{{.Token}}">
<button name="decision" value="approve">Approve</button><button name="decision" value="deny">Cancel</button>
</form>{{template "bottom"}}{{end}}

{{define "connections"}}{{template "top" "Connected apps"}}
{{range .}}<form method="post" action="/oauth/connections"><p><strong>{{.Host}}</strong> ({{with .Client}}{{.}}{{else}}no name{{end}})<br>Approved {{.Created}}, {{with .Used}}last used {{.}}{{else}}not used yet{{end}}</p>
<input type="hidden" name="id" value="{{.ID}}"><button>Revoke</button></form>{{else}}<p>None.</p>{{end}}{{template "bottom"}}{{end}}
`))

// render shows a page. formTarget is where a form on it may lead, besides this site.
func render(w http.ResponseWriter, status int, name string, data any, formTarget string) {
	var b bytes.Buffer
	if err := pages.ExecuteTemplate(&b, name, data); err != nil {
		http.Error(w, "The page could not be made.", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'"+formTarget+"; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	// Not no-referrer: the browser would then send "Origin: null" with the form.
	h.Set("Referrer-Policy", "same-origin")
	w.WriteHeader(status)
	w.Write(b.Bytes()) //nolint:errcheck // the browser is gone
}

func problemPage(w http.ResponseWriter, status int, text string) {
	render(w, status, "problem", text, "")
}

// PrivateHandler serves /oauth/consent and /oauth/connections, where the user sees
// and ends connections. Mount it at both paths, on the private listener only.
func (s *Server) PrivateHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodPost {
			// Browsers send Origin with every form. This is on top of tmpauth's SameSite cookie and the token in the form.
			if r.Header.Get("Origin") != s.issuer {
				problemPage(w, http.StatusForbidden, "The form came from another site.")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			if err := r.ParseForm(); err != nil {
				problemPage(w, http.StatusBadRequest, "The form could not be read.")
				return
			}
		}
		var err error
		switch {
		case r.URL.Path == "/oauth/consent" && r.Method == http.MethodGet:
			err = s.showConsent(w, r)
		case r.URL.Path == "/oauth/consent":
			err = s.decide(w, r)
		case r.URL.Path == "/oauth/connections" && r.Method == http.MethodGet:
			err = s.showConnections(w, r)
		case r.URL.Path == "/oauth/connections":
			if err = s.inTx(r.Context(), func(tx *sql.Tx) error { return revoke(r.Context(), tx, r.PostForm.Get("id")) }); err == nil {
				http.Redirect(w, r, "/oauth/connections", http.StatusSeeOther)
			}
		default:
			http.NotFound(w, r)
		}
		if err != nil {
			s.log.ErrorContext(r.Context(), "OAuth request failed", "path", r.URL.Path, "error", err)
			problemPage(w, http.StatusInternalServerError, "Something went wrong. Try again.")
		}
	})
}

const expiredText = "This request has expired or was already answered. Click Connect in Claude again."

func (s *Server) showConsent(w http.ResponseWriter, r *http.Request) error {
	id, token := r.URL.Query().Get("r"), random(32)
	var name, redirect string
	err := s.inTx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `UPDATE oauth_requests SET form_hash = ? WHERE id_hash = ? AND expires_at > ?`, hash(token), hash(id), s.now().UnixMilli()); err != nil {
			return err
		}
		return tx.QueryRowContext(r.Context(), `SELECT c.name, q.redirect_uri FROM oauth_requests q JOIN oauth_clients c ON c.id = q.client_id WHERE q.form_hash = ?`, hash(token)).Scan(&name, &redirect)
	})
	if errors.Is(err, sql.ErrNoRows) {
		problemPage(w, http.StatusNotFound, expiredText)
		return nil
	} else if err != nil {
		return err
	}
	u, err := url.Parse(redirect)
	if err != nil {
		return err
	}
	render(w, http.StatusOK, "consent", map[string]any{
		"ID": id, "Token": token, "Client": name, "Redirect": redirect, "Host": u.Host, "Local": isLoopback(u.Hostname()),
		// The browser applies form-action to the redirect after the form too.
	}, " "+u.Scheme+"://"+u.Host)
	return nil
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) error {
	decision := r.PostForm.Get("decision")
	if decision != "approve" && decision != "deny" {
		problemPage(w, http.StatusBadRequest, "Choose Approve or Cancel.")
		return nil
	}
	redirect, state, code, err := s.answer(r.Context(), r.PostForm.Get("r"), r.PostForm.Get("token"), decision == "approve")
	if errors.Is(err, sql.ErrNoRows) {
		problemPage(w, http.StatusBadRequest, expiredText)
		return nil
	} else if err != nil {
		return err
	}
	if code == "" {
		s.sendBack(w, r, redirect, url.Values{"error": {"access_denied"}}, state)
	} else {
		s.sendBack(w, r, redirect, url.Values{"code": {code}}, state)
	}
	return nil
}

// answer uses up a request. With an approval it makes a grant and a code.
func (s *Server) answer(ctx context.Context, id, token string, approve bool) (redirect, state, code string, err error) {
	now := s.now()
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var client, challenge, resource string
		if err := tx.QueryRowContext(ctx, `DELETE FROM oauth_requests WHERE id_hash = ? AND form_hash = ? AND expires_at > ?
			RETURNING client_id, redirect_uri, state, code_challenge, resource`, hash(id), hash(token), now.UnixMilli()).
			Scan(&client, &redirect, &state, &challenge, &resource); err != nil || !approve {
			return err
		}
		grant := random(16)
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants (id, client_id, redirect_uri, resource, created_at) VALUES (?, ?, ?, ?, ?)`, grant, client, redirect, resource, now.UnixMilli()); err != nil {
			return err
		}
		code = random(32)
		_, err := tx.ExecContext(ctx, `INSERT INTO oauth_codes (code_hash, grant_id, code_challenge, expires_at) VALUES (?, ?, ?, ?)`, hash(code), grant, challenge, now.Add(codeTTL).UnixMilli())
		return err
	})
	return redirect, state, code, err
}

// showConnections lists what was approved, newest first.
func (s *Server) showConnections(w http.ResponseWriter, r *http.Request) error {
	found, err := s.db.QueryContext(r.Context(), `SELECT g.id, c.name, g.redirect_uri, g.created_at, g.last_used_at
		FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id
		WHERE EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.grant_id = g.id AND t.expires_at > ?) ORDER BY g.created_at DESC`, s.now().UnixMilli())
	if err != nil {
		return err
	}
	defer found.Close()
	type row struct{ ID, Host, Client, Created, Used string }
	var rows []row
	for found.Next() {
		var x row
		var created int64
		var used sql.NullInt64
		if err := found.Scan(&x.ID, &x.Client, &x.Host, &created, &used); err != nil {
			return err
		}
		x.Created = time.UnixMilli(created).UTC().Format(time.DateOnly)
		if u, err := url.Parse(x.Host); err == nil {
			x.Host = u.Host
		}
		if used.Valid {
			x.Used = time.UnixMilli(used.Int64).UTC().Format("2006-01-02 15:04 UTC")
		}
		rows = append(rows, x)
	}
	if err := found.Err(); err != nil {
		return err
	}
	render(w, http.StatusOK, "connections", rows, "")
	return nil
}
