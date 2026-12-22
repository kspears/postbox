package mail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Each account gets at most this many command connections, opened on demand, and this many more
// for downloads. Dovecot allows 10 per user and IP; with one for change notifications, that leaves
// room for the person's other mail apps on the same network.
const (
	commandConns = 2
	streamConns  = 2
)

// A connection unused for this long is logged out.
const idleTimeout = 5 * time.Minute

// The longest one request's IMAP work may take. A server that stops answering mid-command
// would otherwise hold the account's connections, and every later request, indefinitely.
var commandTimeout = 30 * time.Second

// A connection is not reused once it is this old. Dovecot keeps a logged-in connection working
// after the password changes, so without a fresh login now and then a session would never learn
// that its password no longer works.
const maxAge = 10 * time.Minute

// Pool keeps logged-in IMAP connections per account so requests do not pay for a login each.
type Pool struct {
	server *Server
	now    func() time.Time
	// program is set only by NewPairPool: connections are then keyed by account and password
	// together, for a program whose callers each hold a password of their own for the same
	// account, and program is the name it logs in with.
	program string

	// PeopleLimit is the most people of each list (From, To, Cc, a conversation's
	// participants) a message or conversation is read with; the rest are counted or marked,
	// never kept. 0, as webmail reads, keeps every one. Set it before the first Do.
	PeopleLimit int
	// LimitHeaderReading makes the pool's header batches and body structures share
	// headerReading's weight with every other pool that sets it, for a program that reads
	// strangers' mailboxes on a small memory limit. Webmail leaves it off and reads as many at
	// once as it is asked to. Set it before the first Do.
	LimitHeaderReading bool
	// SnippetLength is the most characters of a conversation's snippet, for a program that
	// cuts it again after redacting it with what follows; 0, as webmail reads, is 160. When
	// set, no snippet ends in "…": Conversation.SnippetCut says whether more text followed.
	// Set it before the first Do.
	SnippetLength int
	// KeepTag reports whether a snippet of plain text keeps an HTML tag it would drop, for a
	// program that masks a number by the words near it, which may be in a tag alone
	// (class="otp"). nil, as webmail reads, drops every one. Set it before the first Do.
	KeepTag func(tag string) bool

	mu       sync.Mutex
	accounts map[string]*accountConns
}

type accountConns struct {
	slots    chan struct{} // one token per command connection that may exist
	streams  chan struct{} // one token per download in progress
	password [32]byte      // SHA-256 of the password the idle connections logged in with
	idle     []idleConn
	users    int // requests holding or waiting for this entry; a pair pool drops it at 0
}

type idleConn struct {
	c       *imapclient.Client
	since   time.Time // returned to the pool
	created time.Time // logged in
}

// NewPool returns a Pool and starts closing connections that stay unused. now is the clock
// connection ages are measured with.
func NewPool(ctx context.Context, server *Server, now func() time.Time) *Pool {
	p := &Pool{server: server, now: now, accounts: map[string]*accountConns{}}
	go p.closeIdle(ctx)
	return p
}

// NewPairPool returns a Pool that keeps each account and password pair's connections apart: a
// request with one password never closes, waits for or reuses another password's connections,
// and each pair has its own connection limits. Its logins name program and send the account's
// made-up address in place of the caller's (LoginAs). A pair's entry is dropped once it has no connections and no requests, so
// wrong passwords leave nothing behind.
func NewPairPool(ctx context.Context, server *Server, now func() time.Time, program string) *Pool {
	p := &Pool{server: server, now: now, program: program, accounts: map[string]*accountConns{}}
	go p.closeIdle(ctx)
	return p
}

// Conn is a connection lent out by Do.
type Conn struct {
	*imapclient.Client
	pool     *Pool
	key      string // the pool entry it belongs to
	password [32]byte
	created  time.Time
	broken   bool
	// ctx is the context of the call using the connection, for the waits inside a command
	// (see headerReading).
	ctx context.Context
}

// context is the context of the call using c.
func (c *Conn) context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// weigh waits, as long as the call lasts, for n bytes of headerReading's weight when the pool
// limits header reading, and returns what gives them back.
func (c *Conn) weigh(n int64) (release func(), err error) {
	if c.pool == nil || !c.pool.LimitHeaderReading {
		return func() {}, nil
	}
	n = min(n, maxHeaderReading)
	if err := headerReading.Acquire(c.context(), n); err != nil {
		return nil, err
	}
	return func() { headerReading.Release(n) }, nil
}

// snippetLength is the pool's SnippetLength, or snippetRunes.
func (p *Pool) snippetLength() int {
	if p.SnippetLength > 0 {
		return p.SnippetLength
	}
	return snippetRunes
}

// peopleLimit is the pool's PeopleLimit.
func (c *Conn) peopleLimit() int {
	if c.pool == nil {
		return 0
	}
	return c.pool.PeopleLimit
}

// key names the pool entry for account and the password with this SHA-256.
func (p *Pool) key(account string, password [32]byte) string {
	if p.program == "" {
		return account
	}
	return account + "\x00" + hex.EncodeToString(password[:])
}

// login logs in the way this pool's kind of program does.
func (p *Pool) login(ctx context.Context, clientIP netip.Addr, account, password string) (*imapclient.Client, error) {
	if p.program != "" {
		return p.server.LoginAs(ctx, p.program, account, password)
	}
	return p.server.Login(ctx, clientIP, account, password)
}

// get lends out a logged-in connection for account. It waits while the account's connections
// are all in use. The error is ErrRefused when the server no longer accepts password, or wraps
// ErrUnreachable.
func (p *Pool) get(ctx context.Context, clientIP netip.Addr, account, password string) (*Conn, error) {
	sum := sha256.Sum256([]byte(password))
	key := p.key(account, sum)
	a := p.acquire(key)
	select {
	case a.slots <- struct{}{}:
	case <-ctx.Done():
		p.release(a)
		return nil, ctx.Err()
	}

	if ic, ok := p.takeIdle(a, sum); ok {
		return &Conn{Client: ic.c, pool: p, key: key, password: sum, created: ic.created}, nil
	}
	c, err := p.login(ctx, clientIP, account, password)
	if err != nil {
		<-a.slots
		p.release(a)
		return nil, err
	}
	return &Conn{Client: c, pool: p, key: key, password: sum, created: p.now()}, nil
}

// acquire returns the entry for key, made if missing, counting one more request on it.
func (p *Pool) acquire(key string) *accountConns {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accounts[key]
	if a == nil {
		a = &accountConns{slots: make(chan struct{}, commandConns), streams: make(chan struct{}, streamConns)}
		p.accounts[key] = a
	}
	a.users++
	return a
}

// release counts one request fewer on a.
func (p *Pool) release(a *accountConns) {
	p.mu.Lock()
	a.users--
	p.mu.Unlock()
}

// takeIdle returns an idle connection that logged in with the same password, or nil. A request
// with a different password means the password changed: the old connections are closed, so the
// new password (or the old one, from an old session) is checked by a fresh login.
func (p *Pool) takeIdle(a *accountConns, password [32]byte) (idleConn, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a.password != password {
		for _, ic := range a.idle {
			go ic.c.Close()
		}
		a.idle, a.password = nil, password
		return idleConn{}, false
	}
	for len(a.idle) > 0 {
		ic := a.idle[len(a.idle)-1]
		a.idle = a.idle[:len(a.idle)-1]
		select {
		case <-ic.c.Closed():
			continue
		default:
		}
		if p.now().Sub(ic.created) >= maxAge {
			go p.server.Logout(ic.c)
			continue
		}
		return ic, true
	}
	return idleConn{}, false
}

func (p *Pool) put(c *Conn) {
	p.mu.Lock()
	a := p.accounts[c.key]
	keep := !c.broken && a.password == c.password
	if keep {
		select {
		case <-c.Client.Closed():
			keep = false
		default:
		}
	}
	if keep {
		a.idle = append(a.idle, idleConn{c: c.Client, since: p.now(), created: c.created})
	}
	p.mu.Unlock()
	if !keep {
		c.Client.Close()
	}
	<-a.slots
	p.release(a)
}

func (p *Pool) closeIdle(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.closeAll()
			return
		case <-ticker.C:
		}
		p.sweep()
	}
}

// sweep logs out connections unused for idleTimeout and, in a pair pool, drops entries nothing
// uses any more.
func (p *Pool) sweep() {
	var stale []*imapclient.Client
	p.mu.Lock()
	for key, a := range p.accounts {
		kept := a.idle[:0]
		for _, ic := range a.idle {
			if p.now().Sub(ic.since) > idleTimeout {
				stale = append(stale, ic.c)
			} else {
				kept = append(kept, ic)
			}
		}
		a.idle = kept
		if p.program != "" && a.users == 0 && len(a.idle) == 0 {
			delete(p.accounts, key)
		}
	}
	p.mu.Unlock()
	for _, c := range stale {
		p.server.Logout(c)
	}
}

func (p *Pool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.accounts {
		for _, ic := range a.idle {
			ic.c.Close()
		}
		a.idle = nil
	}
}

// Account is what Do needs to act for a signed-in person.
type Account struct {
	ClientIP netip.Addr
	Name     string
	Password string
}

// Do runs fn on a pooled connection for acct. A connection whose command failed for any reason
// other than the server's own NO or BAD answer, or panicked, is closed rather than reused. A
// refused login returns ErrRefused.
//
// The whole call, waiting for a connection included, is limited to commandTimeout. When the
// limit passes or ctx ends, the connection is closed under the command, which then fails.
func (p *Pool) Do(ctx context.Context, acct Account, fn func(*Conn) error) error {
	limited, cancel := context.WithTimeoutCause(ctx, commandTimeout, ErrUnreachable)
	defer cancel()
	c, err := p.get(limited, acct.ClientIP, acct.Name, acct.Password)
	if err != nil {
		if ctx.Err() == nil && limited.Err() != nil {
			return fmt.Errorf("%w: no connection free within %s", ErrUnreachable, commandTimeout)
		}
		return err
	}
	defer p.put(c)
	stop := context.AfterFunc(limited, func() { c.Client.Close() })
	// Should fn panic, the connection is in a state nothing knows, and is closed, not reused.
	c.broken, c.ctx = true, limited
	err = fn(c)
	c.broken, c.ctx = false, nil
	stop()

	var status *imap.Error
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		c.broken = true
		return ctx.Err()
	case limited.Err() != nil:
		c.broken = true
		return fmt.Errorf("%w: no answer within %s", ErrUnreachable, commandTimeout)
	case errors.As(err, &status):
		// The server answered NO or BAD; the connection itself is fine.
		return err
	default:
		c.broken = true
		return errors.Join(ErrUnreachable, err)
	}
}

// Stream runs fn on a connection of its own, logged in for this call and closed after it, for
// work that may outlast commandTimeout and should not hold up the account's other requests: a
// download on a slow link. It ends with ctx. Waiting for one of the account's stream slots is
// limited to commandTimeout.
func (p *Pool) Stream(ctx context.Context, acct Account, fn func(*Conn) error) error {
	a := p.acquire(p.key(acct.Name, sha256.Sum256([]byte(acct.Password))))
	defer p.release(a)
	wait, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	select {
	case a.streams <- struct{}{}:
	case <-wait.Done():
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: no download slot free within %s", ErrUnreachable, commandTimeout)
	}
	defer func() { <-a.streams }()

	login, cancelLogin := context.WithTimeout(ctx, commandTimeout)
	c, err := p.login(login, acct.ClientIP, acct.Name, acct.Password)
	cancelLogin()
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	err = fn(&Conn{Client: c, pool: p, ctx: ctx})
	var status *imap.Error
	switch {
	case err == nil, ctx.Err() != nil, errors.As(err, &status):
		return err
	default:
		return errors.Join(ErrUnreachable, err)
	}
}
