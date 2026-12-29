//go:build live

// Live checks against the real archives: go test -tags live -run Live -v .
package main

import (
	"log"
	"os"
	"testing"
	"time"
)

func TestLive(t *testing.T) {
	log.SetOutput(os.Stderr)
	src, err := newSource(os.Getenv("REDDIT_SOURCE"), arcticURL, pullpushURL)
	if err != nil {
		t.Fatal(err)
	}
	s := session(t, src)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"get_thread", map[string]any{"url_or_id": "z1c9z", "comment_limit": 15}},
		{"search_posts", map[string]any{"subreddit": "golang", "after": "2020-01-01", "before": "2020-02-01", "limit": 10, "sort": "asc"}},
	} {
		start := time.Now()
		text, isErr := call(t, s, c.tool, c.args)
		t.Logf("%s %v took %s\n%s", c.tool, c.args, time.Since(start).Round(time.Millisecond), text)
		if isErr {
			t.Errorf("%s failed", c.tool)
		}
	}
}
