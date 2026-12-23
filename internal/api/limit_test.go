package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// oneMessage is a mail server holding one HTML message, uid 7, and counts the times its body is
// fetched.
func oneMessage(t *testing.T, deps *Deps) *atomic.Int32 {
	t.Helper()
	const html = "<p>Hello there</p>"
	var fetched atomic.Int32
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return fmt.Sprintf("* 1 FETCH (UID 7 BODYSTRUCTURE (\"text\" \"html\" (\"charset\" \"utf-8\") NIL NIL \"8bit\" %d 1 NIL NIL NIL NIL))\r\n%s OK done\r\n", len(html), tag), false
		case strings.Contains(line, "BODY.PEEK[TEXT]"):
			fetched.Add(1)
			return fmt.Sprintf("* 1 FETCH (UID 7 BODY[TEXT]<0> {%d}\r\n%s)\r\n%s OK done\r\n", len(html), html, tag), false
		}
		return tag + " OK\r\n", false
	})
	deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
	return &fetched
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// An account's requests waiting for their turn hold one fetched message between them and no mail
// connection, and give up their places when the browser goes away.
func TestReadsWaitingForTheirTurn(t *testing.T) {
	deps := newDeps(t)
	fetched := oneMessage(t, &deps)
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewHandler(dist, deps))
	defer srv.Close()
	read := func(ctx context.Context) (int, string, error) {
		r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/body?folder=INBOX&uid=7", nil)
		r.AddCookie(cookie)
		res, err := srv.Client().Do(r)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return res.StatusCode, string(body), err
	}

	var busy []func()
	for i := range maxProcessing {
		done, err := processing.Acquire(t.Context(), fmt.Sprintf("other%d@example.test", i))
		if err != nil {
			t.Fatal(err)
		}
		// Given back when the test fails early, too: requests waiting for one would keep the server
		// from closing.
		done = sync.OnceFunc(done)
		defer done()
		busy = append(busy, done)
	}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if status, _, err := read(ctx); err == nil {
				t.Errorf("answered %d while every place was taken", status)
			}
		})
	}
	eventually(t, "one body fetched", func() bool { return fetched.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := fetched.Load(); n != 1 {
		t.Errorf("%d bodies fetched and held for one account, want 1", n)
	}
	// Both of the account's connections are free for its other requests.
	both := make(chan struct{}, 2)
	acct := mail.Account{Name: "a@example.test", Password: sessionPassword}
	for range 2 {
		wg.Go(func() {
			deps.Mail.Do(t.Context(), acct, func(*mail.Conn) error {
				both <- struct{}{}
				eventually(t, "two connections at once", func() bool { return len(both) == 2 })
				return nil
			})
		})
	}
	eventually(t, "two connections at once", func() bool { return len(both) == 2 })

	leave()
	wg.Wait()
	eventually(t, "every place given up", func() bool { return opening.Held() == 0 })
	if n := processing.Held(); n != maxProcessing {
		t.Errorf("%d places held, want the others' %d", n, maxProcessing)
	}
	busy[0]()
	status, body, err := read(t.Context())
	if err != nil || status != 200 || !strings.Contains(body, "<p>Hello there</p>") {
		t.Errorf("once a place was free: %d %q %v", status, body, err)
	}
	for _, done := range busy[1:] {
		done()
	}
}

// Work that panics gives its places back: net/http recovers, and the server goes on.
func TestPanicGivesPlacesBack(t *testing.T) {
	deps := newDeps(t)
	oneMessage(t, &deps)
	a := &apiHandler{Deps: deps}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		s := &session.Session{Account: "a@example.test", Password: sessionPassword}
		a.withMessage(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/body", nil), s,
			func(*mail.Conn) error { return nil }, func() error { panic("crafted") })
	}()
	if opening.Held() != 0 || processing.Held() != 0 {
		t.Errorf("%d and %d places still held", opening.Held(), processing.Held())
	}
}
