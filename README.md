# reddit-mcp

A read-only Reddit archive [MCP](https://modelcontextprotocol.io) server for
historical posts and threads. It needs no Reddit account or API key.

It is a Go port of
[ekatiyar/simple-reddit-mcp](https://github.com/ekatiyar/simple-reddit-mcp)
(MIT): the same six tools, arguments, limits, URL parsing and compact markdown,
with [PullPush](https://pullpush.io/) added as a second source, served over
Streamable HTTP with a sign-in.

## Tools

| Tool | |
| --- | --- |
| `get_thread` | A post and its comment tree, from any reddit URL or id |
| `get_posts`, `get_comments` | Bulk lookup by id (up to 500) |
| `search_posts`, `search_comments` | By subreddit, author, keyword, date |
| `search_subreddits` | By name, prefix, size or age (Arctic Shift only) |

All are read-only and idempotent. Every answer names the source it came from.

## Sources

`REDDIT_SOURCE` is `auto` (default), `arctic_shift` or `pullpush`.

- **auto** asks [Arctic Shift](https://github.com/ArthurHeitmann/arctic_shift)
  first. If it is out (unreachable, 5xx, a redirect, or not JSON) the call goes
  to PullPush, and Arctic Shift is skipped for 10 minutes. A bad request, a rate
  limit or a "not found" does not fall back.
- **PullPush** can be slow, and takes one request at a time. These need Arctic
  Shift and return an error without it: subreddit search, share links
  (`/r/<sub>/s/<code>`), the `url` filter and `search_comments` by `parent_id`.
  A long thread is read 100 comments at a time, oldest first, and says when
  `comment_limit` or the 90 second limit cut it short.
- Arctic Shift's `score` and `num_comments` are placeholders for posts under
  about 36 hours old. PullPush's are as of when it archived the item.
- PullPush sometimes answers an address with a Cloudflare challenge. The server
  reports that as an error and does not try to get around it.

## Sign-in

`/mcp` takes OAuth tokens that the server issues itself (dynamic registration,
PKCE, rotating refresh tokens). Approving a connection happens on a page that
must be behind [tmpauth](https://github.com/tmpim/tmpauth-traefik), or another
sign-in proxy: the server does not check who is there.

So it listens on two ports:

| Port | Serves | Who may reach it |
| --- | --- | --- |
| public | `/mcp`, `/oauth/{authorize,register,token,revoke}`, discovery, `/healthz` | anyone |
| private | `/oauth/consent`, `/oauth/connections` (see and revoke) | only the sign-in proxy |

Route exactly the public paths to the public port, and everything else through
the sign-in to the private port. Add `https://your-host/mcp` to Claude as a
custom connector.

| Variable | Default | |
| --- | --- | --- |
| `REDDIT_MCP_PUBLIC_URL` | `http://` and the public address | The origin entered in Claude. Needs https unless local |
| `REDDIT_MCP_PUBLIC_ADDR` | `127.0.0.1:8081` (`:8081` in the image) | |
| `REDDIT_MCP_PRIVATE_ADDR` | `127.0.0.1:8080` (`:8080` in the image) | |
| `REDDIT_MCP_DATA_DIR` | `data` (`/data` in the image) | SQLite file with hashes of the tokens |
| `REDDIT_SOURCE` | `auto` | |

Live checks against the real archives: `go test -tags live -run Live -v .`

Images for `linux/amd64` and `linux/arm64` are built and pushed to
`ghcr.io/1lann/reddit-mcp` on every push to `main`; the run summary has the
digest.

## Licence

MIT. The original work is Copyright (c) 2026 ekatiyar; see [LICENSE](LICENSE).
