package mailmcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kspears/postbox/internal/account"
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
	msgBusy           = "Too many requests at once for this mailbox. Try again when one has finished."
	msgTooLarge       = "The request is too large."
	msgBatch          = "Send one JSON-RPC message per request: batches are not accepted."
)

// The largest MCP request body accepted. The largest call is a save_draft with every argument
// at its cap (see tools_draft.go): about 430 KB even with each character written as a
// twelve-byte JSON escape.
const maxBody = 512 << 10

// maxInFlight is how many requests one signed-in mailbox may have in progress at once, so one
// app password cannot hold the connections, memory and processor every mailbox shares.
const maxInFlight = 4

// inFlight counts each mailbox's requests in progress. A mailbox's entry goes at zero.
type inFlight struct {
	mu sync.Mutex
	n  map[string]int
}

// start counts a request for mailbox, or reports false when it already has maxInFlight.
func (f *inFlight) start(mailbox string) (release func(), ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.n[mailbox] >= maxInFlight {
		return nil, false
	}
	if f.n == nil {
		f.n = map[string]int{}
	}
	f.n[mailbox]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.n[mailbox]--; f.n[mailbox] == 0 {
			delete(f.n, mailbox)
		}
	}, true
}

// answerWriteTimeout bounds writing a signed-in request's answer, from its first byte: a
// client that stops reading would otherwise hold one of its mailbox's maxInFlight places, the
// request's handler blocked in the write, until it disconnects. The answer is written whole once
// the tool has finished (JSONResponse), so the time a tool takes does not count.
var answerWriteTimeout = 30 * time.Second

// deadlineWriter sets the connection's write deadline when the answer starts to be written.
type deadlineWriter struct {
	http.ResponseWriter
	started bool
}

func (d *deadlineWriter) start() {
	if !d.started {
		d.started = true
		http.NewResponseController(d.ResponseWriter).SetWriteDeadline(time.Now().Add(answerWriteTimeout))
	}
}

func (d *deadlineWriter) WriteHeader(code int) {
	d.start()
	d.ResponseWriter.WriteHeader(code)
}

func (d *deadlineWriter) Write(b []byte) (int, error) {
	d.start()
	return d.ResponseWriter.Write(b)
}

func (d *deadlineWriter) Flush() {
	d.start()
	http.NewResponseController(d.ResponseWriter).Flush()
}

func (d *deadlineWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// session is the signed-in mailbox a request acts for.
type session struct {
	mailbox  string
	password string
	caller   netip.Addr
	// done is closed when the HTTP request ends, the caller gone. The SDK does not end a tool's
	// context then, in stateless mode, so read-only tools end their work on it (see readTool).
	done <-chan struct{}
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
	inFlight inFlight
	unsub    *unsubscriber
	mcp      http.Handler
	// store is where the cleanup instructions live; nil keeps them in the mailbox.
	store InstructionsStore
	// prepared holds the mailboxes whose folders prepare has made sure of.
	prepared sync.Map
	// logMoved holds the mailboxes whose older log messages moveOldLog has moved.
	logMoved sync.Map
	// logName is the log's folder's full name, once known.
	logName atomic.Pointer[string]
}

func (h *Handler) now() time.Time { return h.clock.Now() }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if testRoute(h, w, r) {
		return
	}
	// Until a request is signed in and counted, its answer closes the connection at once.
	// After the handler, net/http reads the rest of an unread body, up to 256 KiB, before it
	// closes or reuses the connection, so a body sent slowly would hold the connection, under
	// the cap on open connections, for as long as the server's ReadTimeout, with no password at
	// all. "Connection: close" alone does not stop that read; a read deadline already past does.
	w.Header().Set("Connection", "close")
	counted := false
	defer func() {
		if !counted {
			endRead(w)
		}
	}()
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

	sess := &session{mailbox: mailbox, password: password, caller: caller, done: r.Context().Done()}
	pair := h.throttle.pair(mailbox, password)
	a, ok := h.throttle.admit(mailbox, caller, pair)
	if !ok {
		h.logf(caller, mailbox, "sign-in", "blocked")
		plain(w, http.StatusTooManyRequests, msgThrottled)
		return
	}
	// A pair already known to be good is counted before it waits for a connection in pool.Do,
	// so its holder cannot pile up requests, and connections under the server's cap, waiting
	// there. Any other pair is held by the throttle's own limits until it signs in, and counted
	// only then, so a wrong password cannot use up the owner's requests.
	// The place is given back however the request ends, a panic included.
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	if a.good {
		if release, ok = h.inFlight.start(mailbox); !ok {
			h.logf(caller, mailbox, "request", "too many at once")
			plain(w, http.StatusTooManyRequests, msgBusy)
			return
		}
	}
	if outcome := h.signIn(r.Context(), sess, a); outcome != "" {
		h.logf(caller, mailbox, "sign-in", outcome)
		switch outcome {
		case "refused":
			plain(w, http.StatusUnauthorized, msgRefused)
		default:
			plain(w, http.StatusServiceUnavailable, msgUnreachable)
		}
		return
	}
	if release == nil {
		if release, ok = h.inFlight.start(mailbox); !ok {
			h.logf(caller, mailbox, "request", "too many at once")
			plain(w, http.StatusTooManyRequests, msgBusy)
			return
		}
	}
	// The body is read only now, so a signed-in caller holds at most maxInFlight connections
	// of a mailbox with slow bodies.
	counted = true
	w.Header().Del("Connection")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			plain(w, http.StatusRequestEntityTooLarge, msgTooLarge)
		} else {
			plain(w, http.StatusBadRequest, "The request body could not be read.")
		}
		return
	}
	// The SDK runs a JSON-RPC batch's calls at once, past maxInFlight, when the request names
	// no protocol or an old one. A single message is an object; anything else is refused here.
	if rest := bytes.TrimLeft(body, " \t\r\n"); len(rest) > 0 && rest[0] != '{' {
		plain(w, http.StatusBadRequest, msgBatch)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	h.mcp.ServeHTTP(&deadlineWriter{ResponseWriter: w}, r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess)))
}

// signIn makes sure the pool holds a working login for the session's pair, logging in when it
// holds none, for an attempt the throttle admitted. The result is empty on success, otherwise
// "refused" or "unreachable".
func (h *Handler) signIn(ctx context.Context, s *session, a *attempt) string {
	// The attempt is closed however sign-in ends; a panic counts as no answer.
	outcome := noAnswer
	defer func() { a.done(outcome) }()
	// Apart from the request, so a caller that gives up before dovecot answers is still
	// counted: dovecot received the login either way. Pool.Do bounds how long it waits.
	err := h.pool.Do(context.WithoutCancel(ctx), s.account(), func(c *pbmail.Conn) error {
		h.prepare(c, s)
		return nil
	})
	switch {
	case err == nil:
		outcome = signedIn
		return ""
	case errors.Is(err, pbmail.ErrRefused):
		outcome = refused
		return "refused"
	default:
		return "unreachable"
	}
}

// prepare makes the server's folder and the log's folder at a mailbox's first sign-in since
// start, not at their first write: mail apps such as Apple Mail rescan the folder list only now
// and then, so a folder made later, in the middle of a cleanup, stays hidden there for a while.
// It also mends a missing subscription. A failure is logged and tried again at the next
// sign-in; the writes make the folders themselves either way.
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
	if err := c.EnsureFolder(h.cfg.Folder); err != nil {
		return err
	}
	return c.EnsureFolder(logFolder)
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

// plain answers a refusal, which closes the connection (see ServeHTTP).
func plain(w http.ResponseWriter, status int, body string) {
	endRead(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write([]byte(body))
}

// endRead makes the answer close the connection without reading what is left of the request.
func endRead(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	http.NewResponseController(w).SetReadDeadline(time.Now())
}

// NewHandler returns the server's HTTP handler and starts sweeping the throttle until ctx
// ends. pool must be a pair pool; it is set to read no more people of a list than a result
// shows, to share the process's limit on header reading, and to read snippets long enough to
// redact their shown part with what follows, with the tags that name a code.
func NewHandler(ctx context.Context, cfg Config, pool *pbmail.Pool, clk *clock.Clock) *Handler {
	pool.PeopleLimit, pool.LimitHeaderReading, pool.SnippetLength = maxPeople, true, snippetRead
	pool.KeepTag = spaceRules.codeWord.MatchString
	h := &Handler{cfg: cfg, pool: pool, clock: clk, throttle: newThrottle(clk.Now),
		unsub: newUnsubscriber(cfg.OwnName, &tls.Config{MinVersion: tls.VersionTLS12})}
	testUnsubscriber(h.unsub, cfg)
	if cfg.AccountAPIURL != "" {
		h.store = account.NewTriage(cfg.AccountAPIURL, cfg.TriageKey)
	}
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
