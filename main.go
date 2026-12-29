// reddit-mcp: a read-only Reddit archive MCP server, a port of
// github.com/ekatiyar/simple-reddit-mcp with PullPush added as a second source.
//
// It listens on two ports, so that a routing mistake cannot open the approval
// page to strangers:
//   - public: OAuth, /mcp (which checks its own tokens) and /healthz. Anything
//     else is a 404.
//   - private: the OAuth approval page. It has no sign-in of its own, so only
//     tmpauth may reach it.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/1lann/reddit-mcp/oauth"
)

// newSource picks what REDDIT_SOURCE asks for.
func newSource(choice, arcticBase, pullpushBase string) (Source, error) {
	c := newClient()
	a := &arctic{c: c, base: arcticBase, pace: arcticPace, timeout: 60 * time.Second}
	p := newPullpush(c, pullpushBase)
	switch cmp.Or(choice, "auto") {
	case "auto":
		a.timeout = 25 * time.Second // leaves time to ask PullPush
		return &auto{first: a, second: p, now: time.Now}, nil
	case "arctic_shift":
		return a, nil
	case "pullpush":
		return p, nil
	}
	return nil, fmt.Errorf("REDDIT_SOURCE is %q; use auto, arctic_shift or pullpush", choice)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	dataDir := cmp.Or(os.Getenv("REDDIT_MCP_DATA_DIR"), "data")
	publicAddr := cmp.Or(os.Getenv("REDDIT_MCP_PUBLIC_ADDR"), "127.0.0.1:8081")
	privateAddr := cmp.Or(os.Getenv("REDDIT_MCP_PRIVATE_ADDR"), "127.0.0.1:8080")
	publicURL := cmp.Or(os.Getenv("REDDIT_MCP_PUBLIC_URL"), "http://"+publicAddr)

	src, err := newSource(os.Getenv("REDDIT_SOURCE"), arcticURL, pullpushURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	db, err := oauth.Open(ctx, filepath.Join(dataDir, "reddit-mcp.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	// The MCP library logs every request otherwise.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	signIn, err := oauth.New(oauth.Config{PublicURL: publicURL, DB: db, Logger: logger})
	if err != nil {
		return err
	}

	failed := make(chan error, 2)
	var servers []*http.Server
	for _, x := range []struct {
		addr    string
		handler http.Handler
	}{
		{publicAddr, signIn.PublicHandler(newMCPHandler(src, logger))},
		{privateAddr, signIn.PrivateHandler()},
	} {
		l, err := net.Listen("tcp", x.addr) // fails if both are the same
		if err != nil {
			return err
		}
		server := &http.Server{Handler: x.handler, ReadTimeout: time.Minute, WriteTimeout: toolTimeout + 30*time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, server)
		go func() { failed <- server.Serve(l) }()
	}
	log.Printf("reddit-mcp %s: public %s, private %s", version, publicAddr, privateAddr)

	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	for {
		select {
		case err := <-failed:
			return err
		case <-hourly.C:
			if err := signIn.Cleanup(ctx); err != nil {
				log.Printf("OAuth cleanup failed: %v", err)
			}
		case <-ctx.Done():
			end, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			for _, server := range servers {
				err = errors.Join(err, server.Shutdown(end))
			}
			return err
		}
	}
}
