package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// fakePool is a Pool in front of a scripted server that accepts the password in accept and
// counts logins and the most connections open at once. Its clock moves only when a test says.
type fakePool struct {
	*Pool
	accept       *atomic.Value
	logins, peak *atomic.Int32
	clock        *clock.Clock
}

func testServer(addr string) *Server {
	return &Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}
}

func poolServer(t *testing.T, password string) fakePool {
	t.Helper()
	accept := &atomic.Value{}
	accept.Store(password)
	logins, open, peak := &atomic.Int32{}, &atomic.Int32{}, &atomic.Int32{}
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch verb {
		case "LOGIN":
			logins.Add(1)
			want := accept.Load().(string)
			if strings.HasSuffix(line, " "+want) || strings.HasSuffix(line, `"`+want+`"`) {
				if n := open.Add(1); n > peak.Load() {
					peak.Store(n)
				}
				return tag + " OK logged in\r\n", false
			}
			return tag + " NO [AUTHENTICATIONFAILED] no\r\n", false
		case "LOGOUT":
			open.Add(-1)
			return "* BYE\r\n" + tag + " OK\r\n", true
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	return fakePool{NewPool(t.Context(), testServer(addr), clk.Now), accept, logins, peak, clk}
}

func acct(password string) Account {
	return Account{ClientIP: ip, Name: "a@example.test", Password: password}
}

func TestPoolReusesConnections(t *testing.T) {
	p := poolServer(t, "pw")
	logins := p.logins
	for range 3 {
		if err := p.Do(context.Background(), acct("pw"), func(c *Conn) error { return c.Noop().Wait() }); err != nil {
			t.Fatal(err)
		}
	}
	if n := logins.Load(); n != 1 {
		t.Errorf("%d logins for three requests, want 1", n)
	}
}

func TestPoolCapsConnectionsPerAccount(t *testing.T) {
	p := poolServer(t, "pw")
	peak := p.peak
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p.Do(context.Background(), acct("pw"), func(c *Conn) error {
				time.Sleep(30 * time.Millisecond)
				return nil
			})
		})
	}
	wg.Wait()
	if n := peak.Load(); n > commandConns {
		t.Errorf("%d connections open at once, want at most %d", n, commandConns)
	}
}

func TestPoolNoticesAChangedPassword(t *testing.T) {
	p := poolServer(t, "old")
	if err := p.Do(context.Background(), acct("old"), func(*Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	p.accept.Store("new")
	// A session with the new password must not reuse the old login, and one with the old
	// password must be told it no longer works.
	if err := p.Do(context.Background(), acct("new"), func(*Conn) error { return nil }); err != nil {
		t.Errorf("new password: %v", err)
	}
	if err := p.Do(context.Background(), acct("old"), func(*Conn) error { return nil }); !errors.Is(err, ErrRefused) {
		t.Errorf("old password: got %v, want ErrRefused", err)
	}
}

func TestPoolRetiresBrokenConnections(t *testing.T) {
	p := poolServer(t, "pw")
	logins := p.logins
	err := p.Do(context.Background(), acct("pw"), func(*Conn) error { return errors.New("connection reset") })
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("got %v, want ErrUnreachable", err)
	}
	p.Do(context.Background(), acct("pw"), func(*Conn) error { return nil })
	if n := logins.Load(); n != 2 {
		t.Errorf("%d logins, want 2: the broken connection was reused", n)
	}
}

// A password changed elsewhere is noticed within maxAge even while the session stays busy.
func TestPoolLogsInAgainAfterMaxAge(t *testing.T) {
	p := poolServer(t, "old")
	logins := p.logins
	use := func() error { return p.Do(context.Background(), acct("old"), func(*Conn) error { return nil }) }
	if err := use(); err != nil {
		t.Fatal(err)
	}
	p.accept.Store("new")
	p.clock.Advance(maxAge - time.Second)
	if err := use(); err != nil {
		t.Errorf("before maxAge the connection is reused: %v", err)
	}
	p.clock.Advance(time.Second)
	if err := use(); !errors.Is(err, ErrRefused) {
		t.Errorf("after maxAge: got %v, want ErrRefused", err)
	}
	if n := logins.Load(); n != 2 {
		t.Errorf("%d logins, want 2", n)
	}
}

// A server that stops answering mid-command must not hold the account's connections for ever.
func TestPoolGivesUpOnAHungServer(t *testing.T) {
	old := commandTimeout
	commandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { commandTimeout = old })

	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		if verb == "NOOP" {
			return "", false // never answer
		}
		return tag + " OK\r\n", false
	})
	p := NewPool(t.Context(), testServer(addr), (&clock.Clock{}).Now)
	hang := func(c *Conn) error { return c.Noop().Wait() }

	var wg sync.WaitGroup
	for range commandConns + 2 {
		wg.Go(func() {
			start := time.Now()
			err := p.Do(context.Background(), acct("pw"), hang)
			if !errors.Is(err, ErrUnreachable) {
				t.Errorf("got %v, want ErrUnreachable", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %s", took)
			}
		})
	}
	wg.Wait()
	// The hung connections were closed, so the next call logs in afresh and works.
	if err := p.Do(context.Background(), acct("pw"), func(*Conn) error { return nil }); err != nil {
		t.Errorf("after the hang: %v", err)
	}
}

func TestPoolStopsWaitingWhenTheRequestEnds(t *testing.T) {
	p := poolServer(t, "pw")
	block := make(chan struct{})
	defer close(block)
	for range commandConns {
		go p.Do(context.Background(), acct("pw"), func(*Conn) error { <-block; return nil })
	}
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := p.Do(ctx, acct("pw"), func(*Conn) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want the request's own deadline", err)
	}
}

// pairServer is a pair Pool in front of a scripted server that accepts every password in
// accept. lines returns every command received so far.
func pairServer(t *testing.T, accept ...string) (p *Pool, logins *atomic.Int32, clk *clock.Clock, lines func() []string) {
	t.Helper()
	logins = &atomic.Int32{}
	var mu sync.Mutex
	var seen []string
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		mu.Lock()
		seen = append(seen, line)
		mu.Unlock()
		switch verb {
		case "LOGIN":
			logins.Add(1)
			for _, pw := range accept {
				if strings.HasSuffix(line, " "+pw) || strings.HasSuffix(line, `"`+pw+`"`) {
					return tag + " OK logged in\r\n", false
				}
			}
			return tag + " NO [AUTHENTICATIONFAILED] no\r\n", false
		case "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		}
		return tag + " OK\r\n", false
	})
	clk = &clock.Clock{}
	return NewPairPool(t.Context(), testServer(addr), clk.Now, "postbox-mcp"), logins, clk, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestPairPoolKeepsPasswordsApart(t *testing.T) {
	p, logins, _, _ := pairServer(t, "one", "two")
	use := func(pw string) error {
		return p.Do(context.Background(), Account{Name: "a@example.test", Password: pw}, func(*Conn) error { return nil })
	}
	for _, pw := range []string{"one", "two", "one", "two"} {
		if err := use(pw); err != nil {
			t.Fatalf("%s: %v", pw, err)
		}
	}
	if err := use("bad"); !errors.Is(err, ErrRefused) {
		t.Fatalf("bad: got %v, want ErrRefused", err)
	}
	// Neither the other good password nor the refused one closed a pair's connection.
	for _, pw := range []string{"one", "two"} {
		if err := use(pw); err != nil {
			t.Fatalf("%s after the others: %v", pw, err)
		}
	}
	if n := logins.Load(); n != 3 {
		t.Errorf("%d logins, want 3: one per good password and the refused one", n)
	}
}

func TestPairPoolCapsConnectionsPerPair(t *testing.T) {
	p, logins, _, _ := pairServer(t, "one")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p.Do(context.Background(), Account{Name: "a@example.test", Password: "one"}, func(*Conn) error {
				time.Sleep(30 * time.Millisecond)
				return nil
			})
		})
	}
	wg.Wait()
	if n := logins.Load(); n > commandConns {
		t.Errorf("%d logins, want at most %d", n, commandConns)
	}
}

func TestPairPoolSendsTheAccountAddress(t *testing.T) {
	p, _, _, lines := pairServer(t, "one")
	err := p.Do(context.Background(), Account{ClientIP: ip, Name: "a@example.test", Password: "one"}, func(*Conn) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := `pbid ID ("name" "postbox-mcp" "x-originating-ip" "` + AccountAddress("a@example.test").String() + `")`
	if got := lines(); len(got) == 0 || got[0] != want {
		t.Errorf("server saw %q", got)
	}
}

func TestPairPoolDropsUnusedEntries(t *testing.T) {
	p, _, clk, _ := pairServer(t, "one")
	p.Do(context.Background(), Account{Name: "a@example.test", Password: "bad"}, func(*Conn) error { return nil })
	if err := p.Do(context.Background(), Account{Name: "a@example.test", Password: "one"}, func(*Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	entries := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.accounts)
	}
	p.sweep()
	if n := entries(); n != 1 {
		t.Errorf("%d entries after the refused login was swept, want 1 (the good pair's idle connection)", n)
	}
	clk.Advance(idleTimeout + time.Second)
	p.sweep()
	if n := entries(); n != 0 {
		t.Errorf("%d entries once the idle connection was closed, want 0", n)
	}
}

// Postbox's own pool keeps one entry per account however many passwords it sees.
func TestPoolKeysByAccountOnly(t *testing.T) {
	p := poolServer(t, "old")
	p.Do(context.Background(), acct("old"), func(*Conn) error { return nil })
	p.accept.Store("new")
	p.Do(context.Background(), acct("new"), func(*Conn) error { return nil })
	p.clock.Advance(idleTimeout + time.Second)
	p.sweep()
	p.mu.Lock()
	n := len(p.accounts)
	p.mu.Unlock()
	if n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}

// A command that panics leaves its connection in a state nothing knows: the connection is
// closed rather than lent out again, and its slot is freed.
func TestPoolDropsConnectionAfterPanic(t *testing.T) {
	p := poolServer(t, "pw")
	for range commandConns + 1 {
		func() {
			defer func() { recover() }()
			p.Do(context.Background(), acct("pw"), func(c *Conn) error { panic("mid-command") })
		}()
	}
	if n := p.logins.Load(); n != commandConns+1 {
		t.Errorf("%d logins for %d panicking requests, want one each", n, commandConns+1)
	}
	if err := p.Do(context.Background(), acct("pw"), func(c *Conn) error { return c.Noop().Wait() }); err != nil {
		t.Fatal(err)
	}
}
