package oauth

import (
	"cmp"
	"context"
	"database/sql"
	"net/url"
	"os"

	_ "modernc.org/sqlite" // pure Go driver
)

// Only hashes of secrets are stored.
const schema = `
CREATE TABLE IF NOT EXISTS oauth_clients (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,    -- chosen by the client, so it proves nothing
    redirect_uris TEXT NOT NULL,    -- JSON list
    created_at    INTEGER NOT NULL
) STRICT;

-- A request that waits for the user's click, for 10 minutes at most.
CREATE TABLE IF NOT EXISTS oauth_requests (
    id_hash        BLOB PRIMARY KEY,
    form_hash      BLOB,             -- the one-time token of the form that was shown last
    client_id      TEXT NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    redirect_uri   TEXT NOT NULL,
    state          TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    resource       TEXT NOT NULL,
    expires_at     INTEGER NOT NULL
) STRICT;

-- One row for each approval. Deleting it is how access is revoked.
CREATE TABLE IF NOT EXISTS oauth_grants (
    id           TEXT PRIMARY KEY,
    client_id    TEXT NOT NULL REFERENCES oauth_clients (id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    resource     TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
) STRICT;

-- Used codes are kept until they are cleaned up, to notice when one comes back.
CREATE TABLE IF NOT EXISTS oauth_codes (
    code_hash      BLOB PRIMARY KEY,
    grant_id       TEXT NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
    code_challenge TEXT NOT NULL,
    expires_at     INTEGER NOT NULL,
    used_at        INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS oauth_codes_grant ON oauth_codes (grant_id);

CREATE TABLE IF NOT EXISTS oauth_tokens (
    token_hash BLOB PRIMARY KEY,
    grant_id   TEXT NOT NULL REFERENCES oauth_grants (id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at INTEGER NOT NULL,
    -- For a refresh token that was used. Its successors are computed from the
    -- token itself and this salt, so that a retry gets the same pair although
    -- only hashes are stored. The salt is removed soon after.
    rotated_at INTEGER,
    salt       BLOB
) STRICT;
CREATE INDEX IF NOT EXISTS oauth_tokens_grant ON oauth_tokens (grant_id);
`

// Open opens the database, or creates it.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	// The driver would create it readable for others.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	params := url.Values{
		"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(NORMAL)"},
		"_txlock": {"immediate"}, // a transaction that reads first could not wait for the lock later
	}
	d, err := sql.Open("sqlite", (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: params.Encode()}).String())
	if err != nil {
		return nil, err
	}
	if _, err := d.ExecContext(ctx, schema); err != nil {
		return nil, cmp.Or(d.Close(), err)
	}
	return d, nil
}
