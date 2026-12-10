package mailmcp

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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

// appPasswordForm is the form mailctl gives every app password.
var appPasswordForm = regexp.MustCompile(`^[a-z]{4}(-[a-z]{4}){3}$`)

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
	throttle *throttle
	mcp      http.Handler
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	caller := h.callerIP(r)
	scheme, password, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	password = strings.TrimSpace(password)
	if !strings.EqualFold(scheme, "Bearer") || password == "" {
		h.logf(caller, mailbox, "sign-in", "no bearer token")
		plain(w, http.StatusUnauthorized, msgNoBearer)
		return
	}
	if !appPasswordForm.MatchString(password) {
		h.logf(caller, mailbox, "sign-in", "not an app password")
		plain(w, http.StatusUnauthorized, msgNotAppPassword)
		return
	}

	sess := &session{mailbox: mailbox, password: password, caller: caller}
	switch outcome := h.signIn(r.Context(), sess); outcome {
	case "":
	case "blocked":
		h.logf(caller, mailbox, "sign-in", outcome)
		plain(w, http.StatusTooManyRequests, msgThrottled)
		return
	case "refused":
		h.logf(caller, mailbox, "sign-in", outcome)
		plain(w, http.StatusUnauthorized, msgRefused)
		return
	default:
		h.logf(caller, mailbox, "sign-in", outcome)
		plain(w, http.StatusServiceUnavailable, msgUnreachable)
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
	err := h.pool.Do(context.WithoutCancel(ctx), s.account(), func(*pbmail.Conn) error { return nil })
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

// callerIP is the caller's address: the proxy's header when one is configured and the
// connection comes from the trusted proxy, otherwise the connection's. The rightmost entry is
// used because a proxy appends the address it saw.
func (h *Handler) callerIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, _ := netip.ParseAddr(host)
	peer = peer.Unmap().WithZone("")
	if h.cfg.ClientIPHeader == "" || peer != h.cfg.TrustedProxy {
		return peer
	}
	if v := r.Header.Values(h.cfg.ClientIPHeader); len(v) > 0 {
		last := v[len(v)-1]
		last = strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
		if ip, err := netip.ParseAddr(last); err == nil {
			return ip.Unmap().WithZone("")
		}
	}
	return peer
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
func NewHandler(ctx context.Context, cfg Config, pool *pbmail.Pool, now func() time.Time) *Handler {
	h := &Handler{cfg: cfg, pool: pool, throttle: newThrottle(now)}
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
