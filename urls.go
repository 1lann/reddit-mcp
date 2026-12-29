package main

// Turns anything a user can paste into bare reddit ids. A port of urls.py from
// ekatiyar/simple-reddit-mcp.

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const base36 = `[a-z0-9]{2,13}`

var (
	commentsRE = regexp.MustCompile(`(?i)/(?:r/[^/]+/)?comments/(` + base36 + `)(?:/[^/]*(?:/(` + base36 + `))?)?/?$`)
	shareRE    = regexp.MustCompile(`^/?(?:r|u|user)/[^/]+/s/[A-Za-z0-9]+$`)
	reddItRE   = regexp.MustCompile(`(?i)^/(` + base36 + `)/?$`)
	prefixedRE = regexp.MustCompile(`(?i)^(t[13])_(` + base36 + `)$`)
	bareRE     = regexp.MustCompile(`(?i)^` + base36 + `$`)
	listSepRE  = regexp.MustCompile(`[,\s]+`)
)

var redditHosts = map[string]bool{"reddit.com": true, "redd.it": true, "reddit-stream.com": true}

const urlHelp = "Pass a reddit thread URL (https://www.reddit.com/r/<sub>/comments/<id>/...), " +
	"a share link (/r/<sub>/s/<code>), a redd.it link, or a bare/prefixed id such as abc123x or t3_abc123x."

func rejectURL(s string) error {
	return badArgf("Could not read a reddit post or comment id from url_or_id=%q. %s", s, urlHelp)
}

// target is what a URL or id points at. Ids are bare; either may be empty.
type target struct{ post, comment string }

// normalizeID returns the bare id, rejecting an id of the other kind.
func normalizeID(value, kind string) (string, error) {
	text := strings.ToLower(strings.TrimSpace(value))
	if m := prefixedRE.FindStringSubmatch(text); m != nil {
		if m[1] != kind {
			return "", badArgf("Expected a %s_ id but got %q.", kind, value)
		}
		return m[2], nil
	}
	if bareRE.MatchString(text) {
		return text, nil
	}
	return "", badArgf("%q is not a base-36 reddit id (e.g. abc123x or %s_abc123x).", value, kind)
}

const maxIDs = 500

// normalizeIDs splits a comma separated id list.
func normalizeIDs(values, kind string) ([]string, error) {
	var items []string
	for _, v := range listSepRE.Split(strings.TrimSpace(values), -1) {
		if v != "" {
			items = append(items, v)
		}
	}
	if len(items) == 0 {
		return nil, badArgf("No ids given.")
	}
	if len(items) > maxIDs {
		return nil, badArgf("Too many ids: %d. At most %d per request.", len(items), maxIDs)
	}
	for i, v := range items {
		id, err := normalizeID(v, kind)
		if err != nil {
			return nil, err
		}
		items[i] = id
	}
	return items, nil
}

// splitPath returns the path of a reddit URL, or the input if it isn't one.
func splitPath(s string) (string, error) {
	text := s
	if strings.Contains(text, "://") {
		u, err := url.Parse(text)
		if err != nil {
			return "", rejectURL(s)
		}
		parts := strings.Split(strings.ToLower(u.Hostname()), ".")
		if len(parts) < 2 || !redditHosts[strings.Join(parts[len(parts)-2:], ".")] {
			return "", rejectURL(s)
		}
		return u.EscapedPath(), nil
	}
	text, _, _ = strings.Cut(text, "#")
	text, _, _ = strings.Cut(text, "?")
	return text, nil
}

// parseTarget reads a URL or id. resolve expands a share link's path into a permalink.
func parseTarget(ctx context.Context, urlOrID string, resolve func(context.Context, string) (string, error)) (target, error) {
	text := strings.TrimSpace(urlOrID)
	if text == "" {
		return target{}, rejectURL(urlOrID)
	}
	if m := prefixedRE.FindStringSubmatch(text); m != nil {
		if strings.EqualFold(m[1], "t3") {
			return target{post: strings.ToLower(m[2])}, nil
		}
		return target{comment: strings.ToLower(m[2])}, nil
	}
	if bareRE.MatchString(text) {
		return target{post: strings.ToLower(text)}, nil
	}

	path, err := splitPath(text)
	if err != nil {
		return target{}, err
	}
	if shareRE.MatchString(path) {
		if resolve == nil {
			return target{}, fmt.Errorf("share link %q resolved to another share link", path)
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		resolved, err := resolve(ctx, path)
		if err != nil {
			return target{}, err
		}
		return parseTarget(ctx, resolved, nil)
	}
	if m := commentsRE.FindStringSubmatch(path); m != nil {
		return target{post: strings.ToLower(m[1]), comment: strings.ToLower(m[2])}, nil
	}
	if m := reddItRE.FindStringSubmatch(path); m != nil {
		return target{post: strings.ToLower(m[1])}, nil
	}
	return target{}, rejectURL(urlOrID)
}
