// Command postbox-mcp is the mail MCP server: it reads and tidies one mailbox per connector,
// signed in with an app password (docs/specs/mail-mcp.md).
package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no time zones, which POSTBOX_TRIAGE_TIME names

	"github.com/kspears/postbox/internal/account"
	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mailmcp"
	"github.com/kspears/postbox/internal/triage"
	"golang.org/x/net/netutil"
)

// maxConnections caps the connections open at once; one past it waits to be accepted until
// another closes. An idle or header-only connection costs about 20 KB, so 12,000 of them ran
// the 256 MB container out of memory; 1,024 of them hold about 20 MB. The reverse proxy keeps
// a pool of idle connections to the server (Caddy's default is 32 a host) and each mailbox has
// at most 4 requests in progress, so ordinary use needs a few dozen.
const maxConnections = 1024

func main() {
	// The server starts itself so to turn one body into text in a child process.
	if len(os.Args) == 2 && os.Args[1] == mailmcp.ConvertArg {
		os.Exit(mailmcp.RunConverter())
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: postbox-mcp\n\nSettings come from POSTBOX_* environment variables; see the README.")
		os.Exit(2)
	}
	if err := serve(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func serve() error {
	cfg, err := mailmcp.FromEnv(os.Getenv)
	if err != nil {
		return err
	}
	server, err := mail.NewServer(cfg.IMAPAddr, cfg.CAFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clk := &clock.Clock{}
	pool := mail.NewPairPool(ctx, server, clk.Now, "postbox-mcp")
	ln, err := listen(cfg.Listen, maxConnections)
	if err != nil {
		return fmt.Errorf("cannot listen on POSTBOX_LISTEN: %w", err)
	}
	handler := mailmcp.NewHandler(ctx, cfg, pool, clk)
	srv := newServer(handler)
	triaged := make(chan struct{})
	if cfg.AccountAPIURL == "" {
		close(triaged)
	} else {
		daily := &mailmcp.Daily{
			Handler: handler, API: account.NewTriage(cfg.AccountAPIURL, cfg.TriageKey), At: cfg.TriageAt,
			Judge: loggedJudge(triage.New(cfg.AnthropicKey, cmp.Or(cfg.TriageModel, triage.DefaultModel))),
		}
		go func() { defer close(triaged); daily.Run(ctx) }()
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	log.Printf("listening on %s", ln.Addr())
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(drain)
	// A triage run stops between steps, so that each move it made is in the log.
	select {
	case <-triaged:
	case <-drain.Done():
	}
	return err
}

// loggedJudge is claude's Judge with a log line of what each run used, and why messages went
// unjudged. The daily runs are made one at a time, so the counts are the run's own.
func loggedJudge(claude *triage.Claude) mailmcp.Judge {
	return func(ctx context.Context, req mailmcp.TriageRequest) []mailmcp.Verdict {
		requests, input, output := claude.Requests, claude.Input, claude.Output
		verdicts := claude.Judge(ctx, req)
		log.Printf("triage: judged %d messages in %d requests, %d input and %d output tokens",
			len(req.Messages), claude.Requests-requests, claude.Input-input, claude.Output-output)
		for _, v := range verdicts {
			if !v.Judged {
				log.Printf("triage: a message was not judged: %q", v.Reason)
				break // the rest of its batch has the same cause
			}
		}
		return verdicts
	}
}

// listen listens on addr with at most max connections open at once.
func listen(addr string, max int) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return netutil.LimitListener(ln, max), nil
}

func newServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// A bearer token and a few headers, 16 KiB with the request line; the default allows
		// 1 MiB. net/http reads 4,096 bytes past MaxHeaderBytes before it refuses; on a
		// kept-alive connection a later request may pass 16 KiB by up to 4 KiB more.
		MaxHeaderBytes: 16<<10 - 4096,
	}
}
