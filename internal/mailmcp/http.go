package mailmcp

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kspears/postbox/internal/clientip"
	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// The answers to refused requests (spec, "Sign-in").
const (
	msgNoMailbox      = "No mailbox in the address. Use /mcp/ followed by your email address."
	msgNotAppPassword = "Sign-in refused. Use an app password, not your account password."
	msgNoBearer       = "Sign-in refused. Send the app password as a bearer token."
	msgRefused        = "Sign-in refused. Check the address and app password in the connector's settings."
	msgUnreachable    = "The mail server is not answering. Try again shortly."
	msgThrottled      = "Too many attempts. Try again in 15 minutes."
)

// The largest MCP request body accepted. Tool arguments are small; the longest is the
// cleanup instructions at 5,000 characters.
const maxBody = 1 << 20

// session is the signed-in mailbox a request acts for.
type session struct {
	mailbox  string
	password string
	caller   netip.Addr
}

type sessionKey struct{}

func sessionFrom(ctx context.Context) *session {
	s, _ := ctx.Value(sessionKey{}).(*session)
	return s
}

// Handler serves /healthz and /mcp/<mailbox>.
type Handler struct {
	cfg      Config
	pool     *pbmail.Pool
	clock    *clock.Clock
	throttle *throttle
	locks    locks
	unsub    *unsubscriber
	mcp      http.Handler
	// prepared holds the mailboxes whose server's folder prepare has made sure of.
	prepared sync.Map
}

func (h *Handler) now() time.Time { return h.clock.Now() }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if testRoute(h, w, r) {
		return
	}
	if r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("ok"))
		return
	}
	escaped := r.URL.EscapedPath()
	if escaped != "/mcp" && !strings.HasPrefix(escaped, "/mcp/") {
		http.NotFound(w, r)
		return
	}
	mailbox, ok := mailboxFromPath(strings.TrimPrefix(strings.TrimPrefix(escaped, "/mcp"), "/"))
	if !ok {
		plain(w, http.StatusNotFound, msgNoMailbox)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		plain(w, http.StatusMethodNotAllowed, "Use POST.")
		return
	}
	caller := clientip.From(r, h.cfg.ClientIPHeader, h.cfg.TrustedProxy)
	scheme, password, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	password = strings.TrimSpace(password)
	if !strings.EqualFold(scheme, "Bearer") || password == "" {
		h.logf(caller, mailbox, "sign-in", "no bearer token")
		plain(w, http.StatusUnauthorized, msgNoBearer)
		return
	}
	if !pbmail.IsAppPasswordForm(password) {
		h.logf(caller, mailbox, "sign-in", "not an app password")
		plain(w, http.StatusUnauthorized, msgNotAppPassword)
		return
	}

	sess := &session{mailbox: mailbox, password: password, caller: caller}
	if outcome := h.signIn(r.Context(), sess); outcome != "" {
		h.logf(caller, mailbox, "sign-in", outcome)
		switch outcome {
		case "blocked":
			plain(w, http.StatusTooManyRequests, msgThrottled)
		case "refused":
			plain(w, http.StatusUnauthorized, msgRefused)
		default:
			plain(w, http.StatusServiceUnavailable, msgUnreachable)
		}
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	h.mcp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
}

// signIn makes sure the pool holds a working login for the session's pair, logging in when it
// holds none. The result is empty on success, otherwise "blocked", "refused" or "unreachable".
func (h *Handler) signIn(ctx context.Context, s *session) string {
	pair := h.throttle.pair(s.mailbox, s.password)
	a, ok := h.throttle.admit(s.mailbox, s.caller, pair)
	if !ok {
		return "blocked"
	}
	// Apart from the request, so a caller that gives up before dovecot answers is still
	// counted: dovecot received the login either way. Pool.Do bounds how long it waits.
	err := h.pool.Do(context.WithoutCancel(ctx), s.account(), func(c *pbmail.Conn) error {
		h.prepare(c, s)
		return nil
	})
	switch {
	case err == nil:
		a.done(signedIn)
		return ""
	case errors.Is(err, pbmail.ErrRefused):
		a.done(refused)
		return "refused"
	default:
		a.done(noAnswer)
		return "unreachable"
	}
}

// prepare makes the server's folder and the log's folder at a mailbox's first sign-in since
// start, not at its first write: mail apps such as Apple Mail rescan the folder list only now
// and then, so a folder made later, in the middle of a cleanup, stays hidden there for a while.
// It also mends a missing subscription, and moves log messages written to the server's folder
// before the log had its own into the log's folder. A failure is logged and tried again at the
// next sign-in; the writes make the folders themselves either way, and the log is read from both.
func (h *Handler) prepare(c *pbmail.Conn, s *session) {
	if _, done := h.prepared.Load(s.mailbox); done {
		return
	}
	if err := h.prepareFolders(c); err != nil {
		h.logf(s.caller, s.mailbox, "prepare folder", err.Error())
		return
	}
	h.prepared.Store(s.mailbox, struct{}{})
}

func (h *Handler) prepareFolders(c *pbmail.Conn) error {
	logFolder, err := h.logFolder(c)
	if err != nil {
		return err
	}
	for _, f := range []string{h.cfg.Folder, logFolder} {
		if err := c.EnsureFolder(f); err != nil {
			return err
		}
	}
	old, err := c.WithFlag(h.cfg.Folder, kwLog, time.Time{}, time.Time{})
	if err != nil || len(old) == 0 {
		return err
	}
	_, err = c.Move(h.cfg.Folder, old, logFolder)
	return err
}

func (s *session) account() pbmail.Account {
	return pbmail.Account{Name: s.mailbox, Password: s.password}
}

// mailboxFromPath reads the one path segment after /mcp/: one bare address, percent-decoded
// and lower-cased.
func mailboxFromPath(segment string) (string, bool) {
	if segment == "" || strings.Contains(segment, "/") {
		return "", false
	}
	v, err := url.PathUnescape(segment)
	if err != nil || len(v) > 254 || strings.ContainsAny(v, "/<>\" []") || !printableASCII(v) {
		return "", false
	}
	v = strings.ToLower(v)
	a, err := mail.ParseAddress(v)
	if err != nil || a.Name != "" || a.Address != v || strings.Count(v, "@") != 1 {
		return "", false
	}
	return v, true
}

// printableASCII reports whether v holds only printable ASCII, so that a mailbox address
// cannot carry control or direction characters into the process log or to dovecot.
func printableASCII(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// logf writes the process log line: caller, mailbox, what was asked and how it ended. Never a
// header value, a password or message content.
func (h *Handler) logf(caller netip.Addr, mailbox, what, outcome string) {
	log.Printf("caller=%s mailbox=%s %s: %s", caller, mailbox, what, outcome)
}

func plain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write([]byte(body))
}

// NewHandler returns the server's HTTP handler and starts sweeping the throttle until ctx
// ends. pool must be a pair pool.
func NewHandler(ctx context.Context, cfg Config, pool *pbmail.Pool, clk *clock.Clock) *Handler {
	h := &Handler{cfg: cfg, pool: pool, clock: clk, throttle: newThrottle(clk.Now),
		unsub: newUnsubscriber(cfg.OwnName, &tls.Config{MinVersion: tls.VersionTLS12})}
	testUnsubscriber(h.unsub, cfg)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				h.throttle.sweep()
			}
		}
	}()
	srv := newMCPServer(h)
	h.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return h
}
