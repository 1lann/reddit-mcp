package main

// The six tools of ekatiyar/simple-reddit-mcp, with the same arguments,
// defaults and limits.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A call has to answer before Cloudflare gives up on it at 100 seconds.
const toolTimeout = 90 * time.Second

const caveat = "\n\nAnswers come from a Reddit archive (Arctic Shift, or PullPush when that is down), and say which. " +
	"Caveat: Arctic Shift backfills vote data ~36h after a post appears, so `score` and `num_comments` on anything " +
	"newer are placeholders (usually 1 and 0); never report them as real counts. PullPush's scores are as of when " +
	"it archived the item, and its newest data lags well behind Reddit."

type output struct {
	MaxChars *int `json:"max_chars,omitempty" jsonschema:"Character budget for the rendered output (default 40000)."`
	Raw      bool `json:"raw,omitempty" jsonschema:"Return the archive's raw JSON instead of markdown."`
}

type getThreadArgs struct {
	URLOrID      string `json:"url_or_id" jsonschema:"A reddit thread URL, share link, redd.it link, or post/comment id (bare or t3_/t1_ prefixed)."`
	CommentLimit *int   `json:"comment_limit,omitempty" jsonschema:"Max comments to fetch, 0-25000 (default 100). Use 0 for post metadata only."`
	ParentID     string `json:"parent_id,omitempty" jsonschema:"Comment id to focus on; only that subtree is returned."`
	SortTop      bool   `json:"sort_top,omitempty" jsonschema:"Order comments by score instead of reddit's tree order."`
	output
}

type getByIDArgs struct {
	IDs    string `json:"ids" jsonschema:"Comma separated ids, bare or prefixed. Up to 500."`
	Fields string `json:"fields,omitempty" jsonschema:"Comma separated field allowlist to shrink the response."`
	output
}

type searchPostsArgs struct {
	Subreddit string `json:"subreddit,omitempty" jsonschema:"Restrict to one subreddit."`
	Author    string `json:"author,omitempty" jsonschema:"Restrict to one author."`
	Query     string `json:"query,omitempty" jsonschema:"Keyword search over title and selftext. Needs subreddit or author on Arctic Shift."`
	Title     string `json:"title,omitempty" jsonschema:"Keyword search over the title only. Needs subreddit or author on Arctic Shift."`
	Selftext  string `json:"selftext,omitempty" jsonschema:"Keyword search over the body only. Needs subreddit or author on Arctic Shift."`
	URL       string `json:"url,omitempty" jsonschema:"Prefix match on the post's outbound URL. Arctic Shift only."`
	After     string `json:"after,omitempty" jsonschema:"Earliest creation date: epoch, ISO date, or relative like 3d / 1year."`
	Before    string `json:"before,omitempty" jsonschema:"Latest creation date, same formats as after."`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Number of posts to return, 1-100 (default 25)."`
	Sort      string `json:"sort,omitempty" jsonschema:"asc or desc by creation time."`
	Fields    string `json:"fields,omitempty" jsonschema:"Comma separated field allowlist to shrink the response."`
	output
}

type searchCommentsArgs struct {
	Subreddit string `json:"subreddit,omitempty" jsonschema:"Restrict to one subreddit."`
	Author    string `json:"author,omitempty" jsonschema:"Restrict to one author. On its own this is a user's comment history."`
	Body      string `json:"body,omitempty" jsonschema:"Keyword search over the comment body. Needs subreddit, author, link_id or parent_id on Arctic Shift."`
	LinkID    string `json:"link_id,omitempty" jsonschema:"Only comments under this post id."`
	ParentID  string `json:"parent_id,omitempty" jsonschema:"Only replies to this comment id. Arctic Shift only."`
	After     string `json:"after,omitempty" jsonschema:"Earliest creation date: epoch, ISO date, or relative like 3d / 1year."`
	Before    string `json:"before,omitempty" jsonschema:"Latest creation date, same formats as after."`
	Limit     *int   `json:"limit,omitempty" jsonschema:"Number of comments to return, 1-100 (default 25)."`
	Sort      string `json:"sort,omitempty" jsonschema:"asc or desc by creation time."`
	Fields    string `json:"fields,omitempty" jsonschema:"Comma separated field allowlist to shrink the response."`
	output
}

type searchSubredditsArgs struct {
	Subreddit       string `json:"subreddit,omitempty" jsonschema:"Exact subreddit name."`
	SubredditPrefix string `json:"subreddit_prefix,omitempty" jsonschema:"Match subreddits whose name starts with this."`
	MinSubscribers  *int   `json:"min_subscribers,omitempty" jsonschema:"Only subreddits with at least this many subscribers."`
	MaxSubscribers  *int   `json:"max_subscribers,omitempty" jsonschema:"Only subreddits with at most this many subscribers."`
	Over18          *bool  `json:"over18,omitempty" jsonschema:"Filter on the NSFW flag."`
	After           string `json:"after,omitempty" jsonschema:"Earliest subreddit creation date: epoch, ISO date, or relative like 1year."`
	Before          string `json:"before,omitempty" jsonschema:"Latest subreddit creation date, same formats as after."`
	Limit           *int   `json:"limit,omitempty" jsonschema:"Number of subreddits to return, 1-1000 (default 25)."`
	Sort            string `json:"sort,omitempty" jsonschema:"asc or desc."`
	SortType        string `json:"sort_type,omitempty" jsonschema:"subscribers (default), created_utc, or subreddit."`
	Fields          string `json:"fields,omitempty" jsonschema:"Comma separated field allowlist to shrink the response."`
	output
}

type tools struct {
	src Source
	now func() time.Time
}

func within(v *int, fallback, lowest, highest int, name string) (int, error) {
	if v == nil {
		return fallback, nil
	}
	if *v < lowest || *v > highest {
		return 0, badArgf("`%s` must be between %d and %d, got %d.", name, lowest, highest, *v)
	}
	return *v, nil
}

func order(sort string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(sort))
	if s != "" && s != "asc" && s != "desc" {
		return "", badArgf("`sort` must be asc or desc, got %q.", sort)
	}
	return s, nil
}

func (t *tools) render(r *Result, o output, narrow string, body func(renderer) []string, data any) (string, error) {
	maxChars := defaultMaxChars
	if o.MaxChars != nil {
		maxChars = max(0, *o.MaxChars)
	}
	if o.Raw {
		return renderRaw(r.Source, r.Notes, data, maxChars)
	}
	head := []string{"_Source: " + r.Source + "._"}
	if r.Source == pullpushName {
		head = []string{"_Source: PullPush. Scores and comment counts are as of when each item was archived._"}
	}
	for _, note := range r.Notes {
		head = append(head, "_"+note+"_")
	}
	return document(head, body(renderer{now: t.now, fresh: r.Source == arcticName}), maxChars, narrow), nil
}

func (t *tools) getThread(ctx context.Context, a getThreadArgs) (string, error) {
	target, err := parseTarget(ctx, a.URLOrID, t.src.ResolveShare)
	if err != nil {
		return "", err
	}
	limit, err := within(a.CommentLimit, 100, 0, 25000, "comment_limit")
	if err != nil {
		return "", err
	}
	q := ThreadQuery{Post: target.post, Focus: target.comment, Limit: limit, SortTop: a.SortTop}
	if a.ParentID != "" {
		if q.Focus, err = normalizeID(a.ParentID, "t1"); err != nil {
			return "", err
		}
	}
	r, err := t.src.Thread(ctx, q)
	if err != nil {
		return "", err
	}
	tree := r.Tree
	if tree == nil {
		tree = []any{}
	}
	return t.render(r, a.output, "comment_limit", func(rd renderer) []string { return rd.thread(r.Post, r.Tree, a.SortTop) },
		thing{"post": r.Post, "comments": tree})
}

func items(r *Result) []thing {
	if r.Items == nil {
		return []thing{}
	}
	return r.Items
}

func (t *tools) getPosts(ctx context.Context, a getByIDArgs) (string, error) {
	ids, err := normalizeIDs(a.IDs, "t3")
	if err != nil {
		return "", err
	}
	r, err := t.src.Posts(ctx, ids, a.Fields)
	if err != nil {
		return "", err
	}
	return t.render(r, a.output, "limit", func(rd renderer) []string { return rd.posts(r.Items) }, items(r))
}

func (t *tools) getComments(ctx context.Context, a getByIDArgs) (string, error) {
	ids, err := normalizeIDs(a.IDs, "t1")
	if err != nil {
		return "", err
	}
	r, err := t.src.Comments(ctx, ids, a.Fields)
	if err != nil {
		return "", err
	}
	return t.render(r, a.output, "limit", func(rd renderer) []string { return rd.comments(r.Items) }, items(r))
}

func (t *tools) searchPosts(ctx context.Context, a searchPostsArgs) (string, error) {
	limit, err := within(a.Limit, 25, 1, 100, "limit")
	if err != nil {
		return "", err
	}
	sort, err := order(a.Sort)
	if err != nil {
		return "", err
	}
	r, err := t.src.SearchPosts(ctx, PostSearch{Subreddit: a.Subreddit, Author: a.Author, Query: a.Query, Title: a.Title,
		Selftext: a.Selftext, URL: a.URL, After: a.After, Before: a.Before, Limit: limit, Sort: sort, Fields: a.Fields})
	if err != nil {
		return "", err
	}
	return t.render(r, a.output, "limit", func(rd renderer) []string { return rd.posts(r.Items) }, items(r))
}

func (t *tools) searchComments(ctx context.Context, a searchCommentsArgs) (string, error) {
	q := CommentSearch{Subreddit: a.Subreddit, Author: a.Author, Body: a.Body, After: a.After, Before: a.Before, Fields: a.Fields}
	var err error
	if a.LinkID != "" {
		if q.LinkID, err = normalizeID(a.LinkID, "t3"); err != nil {
			return "", err
		}
	}
	if a.ParentID != "" {
		if q.ParentID, err = normalizeID(a.ParentID, "t1"); err != nil {
			return "", err
		}
	}
	if q.Limit, err = within(a.Limit, 25, 1, 100, "limit"); err != nil {
		return "", err
	}
	if q.Sort, err = order(a.Sort); err != nil {
		return "", err
	}
	r, err := t.src.SearchComments(ctx, q)
	if err != nil {
		return "", err
	}
	return t.render(r, a.output, "limit", func(rd renderer) []string { return rd.comments(r.Items) }, items(r))
}

func (t *tools) searchSubreddits(ctx context.Context, a searchSubredditsArgs) (string, error) {
	limit, err := within(a.Limit, 25, 1, 1000, "limit")
	if err != nil {
		return "", err
	}
	sort, err := order(a.Sort)
	if err != nil {
		return "", err
	}
	r, err := t.src.SearchSubreddits(ctx, SubredditSearch{Subreddit: a.Subreddit, Prefix: a.SubredditPrefix,
		MinSubscribers: a.MinSubscribers, MaxSubscribers: a.MaxSubscribers, Over18: a.Over18,
		After: a.After, Before: a.Before, Limit: limit, Sort: sort, SortType: a.SortType, Fields: a.Fields})
	if err != nil {
		return "", err
	}
	return t.render(r, a.output, "limit", func(rd renderer) []string { return rd.subreddits(r.Items) }, items(r))
}

// add registers a tool whose failures reach the model as readable tool errors.
func add[A any](s *mcp.Server, name, description string, run func(context.Context, A) (string, error)) {
	open := true
	mcp.AddTool(s, &mcp.Tool{
		Name:        name,
		Description: description + caveat,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &open},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args A) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, toolTimeout)
		defer cancel()
		text, err := run(ctx, args)
		if err != nil {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}, IsError: true}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	})
}

func newMCPHandler(src Source, logger *slog.Logger) *mcp.StreamableHTTPHandler {
	t := &tools{src: src, now: time.Now}
	s := mcp.NewServer(&mcp.Implementation{Name: "reddit", Title: "Reddit Archive", Version: version}, &mcp.ServerOptions{
		Instructions: "Read-only access to archived Reddit posts and comments, best for historical threads. " +
			"Use get_thread for any reddit URL or id the user gives.",
		Logger: logger,
	})
	add(s, "get_thread", "Read a reddit post and its comment tree from any reddit URL or id.\n\n"+
		"The primary tool: give it whatever the user pasted. Comments come back as an indented markdown tree; "+
		"collapsed branches show as `[+N more replies]`.", t.getThread)
	add(s, "get_posts", "Look up posts in bulk by id.\n\nUse when you already have post ids (for example from "+
		"`search_comments` results) and want their titles, authors and scores.", t.getPosts)
	add(s, "get_comments", "Look up comments in bulk by id.\n\nUse for the comment ids returned inside a "+
		"`[+N more replies]` marker, or any comment permalink you already resolved.", t.getComments)
	add(s, "search_posts", "Find posts by subreddit, author, keyword or date range.\n\nOn Arctic Shift, keyword "+
		"parameters (`query`, `title`, `selftext`) are only accepted together with `subreddit` or `author`, and a "+
		"date range makes them reliable.", t.searchPosts)
	add(s, "search_comments", "Find comments by subreddit, author, keyword, post or date range.\n\nWith `author` "+
		"alone this doubles as user comment history. Comment keyword search is the slowest: pair `body` with a "+
		"subreddit, an author or a date range.", t.searchComments)
	add(s, "search_subreddits", "Find subreddits by name, prefix, subscriber count or age. Needs Arctic Shift.\n\n"+
		"Subreddit records are refreshed infrequently, so subscriber counts lag reality.", t.searchSubreddits)
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: logger})
}
