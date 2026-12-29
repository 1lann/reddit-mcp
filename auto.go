package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"
)

// After an outage Arctic Shift is left alone this long, so that calls don't wait on it.
const skipFor = 10 * time.Minute

// auto prefers Arctic Shift and uses PullPush while Arctic Shift is out.
type auto struct {
	first, second Source
	now           func() time.Time

	mu        sync.Mutex
	skipUntil time.Time
	reason    error
}

func (a *auto) down() (error, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reason, a.now().Before(a.skipUntil)
}

// fallback runs call on Arctic Shift, and on PullPush if that is an outage. A
// bad request, a rate limit or a "not found" is answered as it is.
func fallback[T any](ctx context.Context, a *auto, call func(Source) (T, error)) (T, error) {
	reason, down := a.down()
	if !down {
		out, err := call(a.first)
		if err == nil || !isOutage(err) || errors.Is(ctx.Err(), context.Canceled) {
			return out, err
		}
		a.mu.Lock()
		a.skipUntil, a.reason = a.now().Add(skipFor), err
		a.mu.Unlock()
		log.Printf("Arctic Shift is out, using PullPush for %s: %v", skipFor, err)
		reason = err
	}
	out, err := call(a.second)
	if err == nil {
		return out, nil
	}
	var unsupported *unsupportedError
	if errors.As(err, &unsupported) {
		return out, failed("%v. Arctic Shift is unavailable right now (%v); it is tried again after 10 minutes.", unsupported, reason)
	}
	var arg *argError
	if errors.As(err, &arg) {
		return out, err
	}
	return out, failed("%s. (Arctic Shift is also unavailable: %v)", strings.TrimSuffix(err.Error(), "."), reason)
}

func (a *auto) Thread(ctx context.Context, q ThreadQuery) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.Thread(ctx, q) })
}

func (a *auto) Posts(ctx context.Context, ids []string, fields string) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.Posts(ctx, ids, fields) })
}

func (a *auto) Comments(ctx context.Context, ids []string, fields string) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.Comments(ctx, ids, fields) })
}

func (a *auto) SearchPosts(ctx context.Context, q PostSearch) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.SearchPosts(ctx, q) })
}

func (a *auto) SearchComments(ctx context.Context, q CommentSearch) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.SearchComments(ctx, q) })
}

func (a *auto) SearchSubreddits(ctx context.Context, q SubredditSearch) (*Result, error) {
	return fallback(ctx, a, func(s Source) (*Result, error) { return s.SearchSubreddits(ctx, q) })
}

func (a *auto) ResolveShare(ctx context.Context, path string) (string, error) {
	return fallback(ctx, a, func(s Source) (string, error) { return s.ResolveShare(ctx, path) })
}
