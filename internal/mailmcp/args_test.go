package mailmcp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// Every free-text argument is refused past its cap before any work that grows with its length:
// these calls would otherwise reach hasLink, the address parser or the mail server.
func TestArgumentCaps(t *testing.T) {
	h := &Handler{cfg: Config{Folder: DefaultFolder}, clock: &clock.Clock{}}
	s := &session{mailbox: "a@example.test"}
	ctx := t.Context()
	long := func(n int) string { return strings.Repeat("é", n) }
	calls := map[string]func() (any, error){
		"folder name": func() (any, error) {
			return h.createFolder(ctx, s, createFolderArgs{Name: long(maxFolderName + 1), Reason: "r"})
		},
		"control character": func() (any, error) { return h.createFolder(ctx, s, createFolderArgs{Name: "Bills\x00", Reason: "r"}) },
		"draft subject": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{"b@example.test"}, Subject: long(maxSubject + 1)})
		},
		"draft body": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{"b@example.test"}, Body: long(maxDraftBody + 1)})
		},
		"reply body": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{ReplyTo: &replyRef{Folder: "INBOX", UID: 1}, Body: long(maxDraftBody + 1)})
		},
		"address": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: []string{long(maxAddress) + "@example.test"}})
		},
		"recipients": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{To: make([]string, maxRecipients), Cc: []string{"c@example.test"}})
		},
		"reply folder": func() (any, error) {
			return h.saveDraft(ctx, s, draftArgs{ReplyTo: &replyRef{Folder: long(maxFolderArg + 1), UID: 1}})
		},
		"list folder": func() (any, error) { return h.listConversations(ctx, s, listArgs{Folder: long(maxFolderArg + 1)}) },
		"cursor": func() (any, error) {
			return h.listConversations(ctx, s, listArgs{Folder: "INBOX", Before: strings.Repeat("1", 1000)})
		},
		"search in": func() (any, error) { return h.search(ctx, s, searchArgs{Query: "x", In: long(maxFolderArg + 1)}) },
		"read folder": func() (any, error) {
			return h.readConversation(ctx, s, readArgs{Folder: long(maxFolderArg + 1), UID: 1})
		},
		"flag folder": func() (any, error) {
			return h.setFlags(ctx, s, flagArgs{Folder: long(maxFolderArg + 1), UIDs: []imap.UID{1}, Read: new(true)})
		},
		"move from": func() (any, error) {
			return h.move(ctx, s, moveArgs{Folder: long(maxFolderArg + 1), UIDs: []imap.UID{1}, To: "trash", Reason: "r"})
		},
		"move to": func() (any, error) {
			return h.move(ctx, s, moveArgs{Folder: "INBOX", UIDs: []imap.UID{1}, To: long(maxFolderArg + 1), Reason: "r"})
		},
		"unsubscribe folder": func() (any, error) {
			return h.unsubscribe(ctx, s, unsubscribeArgs{Folder: long(maxFolderArg + 1), UID: 1})
		},
		"restore entry": func() (any, error) { return h.restore(ctx, s, restoreArgs{Entries: []string{long(maxEntryID + 1)}}) },
	}
	// A refusal for length names the cap.
	caps := map[string]string{"cursor": "40", "restore entry": "64"}
	for name, call := range calls {
		var ue userError
		if _, err := call(); !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want a refusal", name, err)
		} else if c, ok := caps[name]; ok && !strings.Contains(err.Error(), c) {
			t.Errorf("%s: %q does not name the cap, %s", name, err, c)
		}
	}
}

// The largest legitimate call, a save_draft with every argument at its cap and every character
// written as a JSON escape, fits the request body limit.
func TestLargestCallFits(t *testing.T) {
	const astral = "\U0001F600" // one character, twelve bytes as a JSON escape
	escaped := func(n int) string { return strings.Repeat(`\ud83d\ude00`, n) }
	addrs := make([]string, maxRecipients)
	for i := range addrs {
		addrs[i] = `"` + escaped(maxAddress) + `"`
	}
	half := maxRecipients / 2
	args := fmt.Sprintf(`{"to":[%s],"cc":[%s],"subject":"%s","body":"%s"}`,
		strings.Join(addrs[:half], ","), strings.Join(addrs[half:], ","), escaped(maxSubject), escaped(maxDraftBody))
	call := `{"jsonrpc":"2.0","id":4294967295,"method":"tools/call","params":{"name":"save_draft","arguments":` + args + `}}`
	var check struct {
		Params struct {
			Arguments draftArgs `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(call), &check); err != nil || !strings.HasPrefix(check.Params.Arguments.Body, astral) {
		t.Fatalf("the call does not decode: %v", err)
	}
	if len(call) > maxBody {
		t.Errorf("the largest call is %d bytes, over the %d byte limit", len(call), maxBody)
	}
}

// Requests for one mailbox past its in-flight cap are refused with 429; other mailboxes go on.
func TestInFlightCap(t *testing.T) {
	var f inFlight
	var done []func()
	for range maxInFlight {
		release, ok := f.start("a@example.test")
		if !ok {
			t.Fatal("refused under the cap")
		}
		done = append(done, release)
	}
	if _, ok := f.start("a@example.test"); ok {
		t.Error("admitted past the cap")
	}
	if release, ok := f.start("b@example.test"); !ok {
		t.Error("another mailbox was refused")
	} else {
		release()
	}
	done[0]()
	if release, ok := f.start("a@example.test"); !ok {
		t.Error("refused after one finished")
	} else {
		release()
	}
	for _, release := range done[1:] {
		release()
	}
	if len(f.n) != 0 {
		t.Errorf("entries left behind: %v", f.n)
	}

	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	for range maxInFlight {
		h.inFlight.start("a@example.test")
	}
	if status, body := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != http.StatusTooManyRequests || body != msgBusy {
		t.Errorf("past the cap: %d %q", status, body)
	}
}

// A request body over the limit never reaches a tool.
func TestRequestBodyLimit(t *testing.T) {
	srv, _ := testHandler(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_folders","arguments":{"x":"` + strings.Repeat("a", maxBody) + `"}}}`
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/mcp/a@example.test", strings.NewReader(body))
	req.RequestURI = ""
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+goodPW)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Errorf("a %d byte body was accepted", len(body))
	}
}

// postBody sends body as a signed-in MCP request with no MCP-Protocol-Version header, which the
// SDK reads as a protocol old enough to allow batches.
func postBody(t *testing.T, url, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+goodPW)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A JSON-RPC batch would carry any number of calls past maxInFlight, so the server refuses
// one before the SDK reads it, however it is spaced; a single call still goes through.
func TestBatchRefused(t *testing.T) {
	srv, _ := testHandler(t)
	url := srv.URL + "/mcp/a@example.test"
	call := `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"list_folders","arguments":{}}}`
	batch := "[" + fmt.Sprintf(call, 1) + "," + fmt.Sprintf(call, 2) + "]"
	for _, lead := range []string{"", " ", "\r\n\t "} {
		if status, body := postBody(t, url, lead+batch); status != http.StatusBadRequest || body != msgBatch {
			t.Errorf("batch after %q: %d %q", lead, status, body)
		}
	}
	if status, body := postBody(t, url, " \n"+initialize); status != http.StatusOK {
		t.Errorf("single call: %d %q", status, body)
	}
}

// A folder the mail server refuses to create is reported in plain words, without the server's
// own text and timings.
func TestFolderRefused(t *testing.T) {
	no := &imap.Error{Type: imap.StatusResponseTypeNo, Code: "CANNOT", Text: "Mailbox name too long (0.001 + 0.000 secs)"}
	err := folderRefused("Bills", fmt.Errorf("create: %w", no))
	var ue userError
	if !errors.As(err, &ue) || strings.Contains(err.Error(), "secs") || !strings.Contains(err.Error(), "Bills") {
		t.Errorf("refusal: %v", err)
	}
	other := errors.New("connection reset")
	if folderRefused("Bills", other) != other || folderRefused("Bills", nil) != nil {
		t.Error("an error that is not a refusal changed")
	}
}

// A pair the throttle already knows is good is counted before it waits for an IMAP connection,
// so a password holder that keeps its own connections busy cannot pile up requests waiting in
// pool.Do: past the mailbox's cap they are refused at once.
func TestKnownPairCountedBeforeWaiting(t *testing.T) {
	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	if status, _ := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	hold, held := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			h.pool.Do(context.Background(), pbmail.Account{Name: "a@example.test", Password: goodPW}, func(*pbmail.Conn) error {
				held <- struct{}{}
				<-hold
				return nil
			})
		})
	}
	<-held
	<-held
	defer wg.Wait()
	defer close(hold)
	client := &http.Client{Timeout: 5 * time.Second}
	send := func() (int, time.Duration) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/a@example.test", strings.NewReader(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+goodPW)
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return 0, time.Since(start)
		}
		resp.Body.Close()
		return resp.StatusCode, time.Since(start)
	}

	// Both connections held by requests of the mailbox's own: its four places are taken.
	for range maxInFlight {
		release, _ := h.inFlight.start("a@example.test")
		defer release()
	}
	var refused, slow atomic.Int32
	var reqs sync.WaitGroup
	for range 100 {
		reqs.Go(func() {
			status, took := send()
			if status == http.StatusTooManyRequests {
				refused.Add(1)
			}
			if took > time.Second {
				slow.Add(1)
			}
		})
	}
	reqs.Wait()
	if refused.Load() != 100 || slow.Load() != 0 {
		t.Errorf("of 100 requests past the cap, %d refused with 429 and %d took over a second", refused.Load(), slow.Load())
	}
}

// A pair known to be good whose password has since been revoked is counted while it signs in
// again; once the mail server refuses it, its place is given back, it loses its standing, and
// its later requests wait under the throttle, uncounted, like any wrong password.
func TestRevokedKnownPair(t *testing.T) {
	var revoked atomic.Bool
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch verb {
		case "LOGIN":
			if revoked.Load() {
				return tag + " NO [AUTHENTICATIONFAILED] no\r\n", false
			}
			return tag + " OK logged in\r\n", false
		case "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	server := &pbmail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}
	pool := pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-mcp")
	h := NewHandler(t.Context(), Config{Folder: DefaultFolder}, pool, clk)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	if status, _ := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	revoked.Store(true)
	clk.Advance(11 * time.Minute) // past the pool's maxAge: the next request logs in afresh
	if status, body := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != http.StatusUnauthorized || body != msgRefused {
		t.Errorf("revoked: %d %q", status, body)
	}
	h.inFlight.mu.Lock()
	left := len(h.inFlight.n)
	h.inFlight.mu.Unlock()
	if left != 0 {
		t.Errorf("the refused request kept its place: %v", h.inFlight.n)
	}
	if a, ok := h.throttle.admit("a@example.test", netip.Addr{}, h.throttle.pair("a@example.test", goodPW)); !ok || a.good {
		t.Errorf("the revoked pair is still known good (admitted %v)", ok)
	}
}

// A write whose client has gone keeps its mailbox's place until the tool has finished: the SDK
// closes a stateless request's session only once its handlers return. So 500 dropped save_draft
// calls, stuck behind the mailbox's write lock, hold four places, the rest are refused at once,
// and nothing piles up.
func TestDroppedWriteHoldsItsPlace(t *testing.T) {
	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	const mailbox = "a@example.test"
	if status, _ := post(t, srv.URL+"/mcp/"+mailbox, "Bearer "+goodPW); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	unlock := h.locks.lock(mailbox)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	before := runtime.NumGoroutine()
	call := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save_draft","arguments":{"to":["b@example.test"],"subject":"s","body":%q}}}`,
		strings.Repeat("\U0001F600", maxDraftBody))
	// A refusal closes the connection before the body is read, so a client still sending its
	// body may see the connection reset instead of the 429: either is a refusal. Only the
	// requests whose tools wait run into the client's deadline.
	var refused, waited atomic.Int32
	var wg sync.WaitGroup
	for range 500 {
		wg.Go(func() {
			// Long enough for every refusal to arrive, even on a loaded machine.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp/"+mailbox, strings.NewReader(call))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+goodPW)
			resp, err := http.DefaultClient.Do(req)
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				waited.Add(1)
			case err != nil:
				refused.Add(1)
			default:
				if resp.StatusCode == http.StatusTooManyRequests {
					refused.Add(1)
				}
				resp.Body.Close()
			}
		})
	}
	wg.Wait()
	places := func() int {
		h.inFlight.mu.Lock()
		defer h.inFlight.mu.Unlock()
		return h.inFlight.n[mailbox]
	}
	if n := places(); n != maxInFlight || waited.Load() != maxInFlight || refused.Load() != 500-maxInFlight {
		t.Errorf("with the clients gone: %d places held, %d of 500 waited, %d refused", n, waited.Load(), refused.Load())
	}
	settled := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+5*maxInFlight && time.Now().Before(settled) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+5*maxInFlight {
		t.Errorf("%d goroutines, from %d", n, before)
	}
	unlock()
	locked = false
	deadline := time.Now().Add(5 * time.Second)
	for places() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := places(); n != 0 {
		t.Errorf("%d places still held after the writes finished", n)
	}
}

// A panic while signing in gives back the request's place and closes the throttle's attempt.
func TestSignInPanicReleases(t *testing.T) {
	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	const mailbox = "a@example.test"
	if status, _ := post(t, srv.URL+"/mcp/"+mailbox, "Bearer "+goodPW); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	h.pool = nil                                     // Pool.Do panics
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // net/http logs each recovered panic
	for _, pw := range []string{goodPW, "bcde-fghi-jklm-nopq"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/"+mailbox, strings.NewReader(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+pw)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Errorf("%s: answered %d, not cut by the panic", pw, resp.StatusCode)
		}
	}
	h.inFlight.mu.Lock()
	n := h.inFlight.n[mailbox]
	h.inFlight.mu.Unlock()
	h.throttle.mu.Lock()
	w := h.throttle.mailbox[mailbox]
	h.throttle.mu.Unlock()
	if n != 0 || w == nil || w.inFlight != 0 {
		t.Errorf("after the panics: %d places held, throttle window %+v", n, w)
	}
}
