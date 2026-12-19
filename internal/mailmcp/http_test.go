package mailmcp

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

const goodPW = "abcd-efgh-ijkl-mnop"

// testHandler serves the handler in front of a scripted IMAP server that accepts goodPW and
// counts logins.
func testHandler(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	logins := &atomic.Int32{}
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch verb {
		case "LOGIN":
			logins.Add(1)
			if strings.HasSuffix(line, `"`+goodPW+`"`) || strings.HasSuffix(line, " "+goodPW) {
				return tag + " OK logged in\r\n", false
			}
			return tag + " NO [AUTHENTICATIONFAILED] no\r\n", false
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
	return srv, logins
}

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func post(t *testing.T, url, auth string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initialize))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRefusalsBeforeTheMailServer(t *testing.T) {
	srv, logins := testHandler(t)
	tests := []struct {
		name, path, auth string
		status           int
		body             string
	}{
		{"no mailbox", "/mcp", "Bearer " + goodPW, 404, msgNoMailbox},
		{"empty mailbox", "/mcp/", "Bearer " + goodPW, 404, msgNoMailbox},
		{"two segments", "/mcp/a@example.test/x", "Bearer " + goodPW, 404, msgNoMailbox},
		{"not an address", "/mcp/nobody", "Bearer " + goodPW, 404, msgNoMailbox},
		{"named address", "/mcp/Bob%20%3Cb@example.test%3E", "Bearer " + goodPW, 404, msgNoMailbox},
		{"address literal", "/mcp/a@%5B1.2.3.4%5D", "Bearer " + goodPW, 404, msgNoMailbox},
		{"line separator", "/mcp/a%E2%80%A8b@example.test", "Bearer " + goodPW, 404, msgNoMailbox},
		{"direction override", "/mcp/a%E2%80%AEb@example.test", "Bearer " + goodPW, 404, msgNoMailbox},
		{"no header", "/mcp/a@example.test", "", 401, msgNoBearer},
		{"lower-case scheme", "/mcp/a@example.test", "bearer correct horse battery", 401, msgNotAppPassword},
		{"basic auth", "/mcp/a@example.test", "Basic eDp5", 401, msgNoBearer},
		{"account password", "/mcp/a@example.test", "Bearer correct horse battery", 401, msgNotAppPassword},
		{"upper case", "/mcp/a@example.test", "Bearer ABCD-EFGH-IJKL-MNOP", 401, msgNotAppPassword},
	}
	for _, tt := range tests {
		status, body := post(t, srv.URL+tt.path, tt.auth)
		if status != tt.status || body != tt.body {
			t.Errorf("%s: %d %q, want %d %q", tt.name, status, body, tt.status, tt.body)
		}
	}
	if n := logins.Load(); n != 0 {
		t.Errorf("%d logins, want none", n)
	}
	for _, p := range []string{"/", "/.well-known/oauth-protected-resource", "/mcpx"} {
		if status, _ := post(t, srv.URL+p, "Bearer "+goodPW); status != 404 {
			t.Errorf("%s: %d, want 404", p, status)
		}
	}
}

func TestOtherMethodsAre405(t *testing.T) {
	srv, _ := testHandler(t)
	resp, err := http.Get(srv.URL + "/mcp/a@example.test")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != "POST" {
		t.Errorf("GET: %d Allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}
}

func TestSignIn(t *testing.T) {
	srv, logins := testHandler(t)
	if status, body := post(t, srv.URL+"/mcp/a@example.test", "Bearer aaaa-bbbb-cccc-dddd"); status != 401 || body != msgRefused {
		t.Errorf("wrong password: %d %q", status, body)
	}
	status, body := post(t, srv.URL+"/mcp/A%40Example.test", "Bearer "+goodPW)
	if status != 200 || !strings.Contains(body, `"postbox-mcp"`) || !strings.Contains(body, "This server reads and tidies one mailbox.") {
		t.Errorf("initialize: %d %s", status, body)
	}
	before := logins.Load()
	if status, _ := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != 200 {
		t.Errorf("second request: %d", status)
	}
	if logins.Load() != before {
		t.Error("the second request logged in again; %40 and @ must share a pair")
	}
}

func TestThrottledSignInIs429(t *testing.T) {
	srv, logins := testHandler(t)
	post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW)
	for i := range perMailboxFails {
		pw := "aaaa-bbbb-cccc-" + strings.Repeat(string(rune('a'+i)), 4)
		post(t, srv.URL+"/mcp/a@example.test", "Bearer "+pw)
	}
	before := logins.Load()
	if status, body := post(t, srv.URL+"/mcp/a@example.test", "Bearer zzzz-zzzz-zzzz-zzzz"); status != 429 || body != msgThrottled {
		t.Errorf("sixth: %d %q", status, body)
	}
	if logins.Load() != before {
		t.Error("the blocked attempt reached the mail server")
	}
	if status, _ := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != 200 {
		t.Errorf("known-good pair: %d", status)
	}
}

func TestHealthz(t *testing.T) {
	srv, _ := testHandler(t)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "ok" {
		t.Errorf("%d %q", resp.StatusCode, b)
	}
}

// folderHandler serves the handler in front of a scripted IMAP server whose every LIST answers
// list, and records every CREATE and SUBSCRIBE.
func folderHandler(t *testing.T, list string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch verb {
		case "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		case "LIST":
			return list + tag + " OK\r\n", false
		case "CREATE", "SUBSCRIBE":
			mu.Lock()
			seen = append(seen, strings.TrimPrefix(line, tag+" "))
			mu.Unlock()
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	server := &pbmail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}
	pool := pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-mcp")
	srv := httptest.NewServer(NewHandler(t.Context(), Config{Folder: DefaultFolder}, pool, clk))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestSignInPreparesTheFolder(t *testing.T) {
	tests := []struct {
		name, list string
		want       []string
	}{
		{"missing", "", []string{`CREATE "Claude"`, `SUBSCRIBE "Claude"`, `CREATE "Claude/Activity log"`, `SUBSCRIBE "Claude/Activity log"`}},
		{"not subscribed", "* LIST () \"/\" Claude\r\n* LIST () \"/\" \"Claude/Activity log\"\r\n",
			[]string{`SUBSCRIBE "Claude"`, `SUBSCRIBE "Claude/Activity log"`}},
		{"subscribed", "* LIST (\\Subscribed) \"/\" Claude\r\n* LIST (\\Subscribed) \"/\" \"Claude/Activity log\"\r\n", nil},
		// The owner deleted Claude and the server made the log's folder again, leaving Claude
		// listed only as its parent.
		{"only a parent", "* LIST (\\NonExistent \\Subscribed) \"/\" Claude\r\n* LIST (\\Subscribed) \"/\" \"Claude/Activity log\"\r\n",
			[]string{`CREATE "Claude"`, `SUBSCRIBE "Claude"`}},
	}
	for _, tt := range tests {
		srv, seen := folderHandler(t, tt.list)
		for range 2 {
			if status, _ := post(t, srv.URL+"/mcp/a@example.test", "Bearer "+goodPW); status != 200 {
				t.Fatalf("%s: sign-in %d", tt.name, status)
			}
		}
		if got := seen(); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q (once, not again at the second sign-in)", tt.name, got, tt.want)
		}
	}
}

// A refusal closes its connection, a wrong password's included; a signed-in request keeps it.
func TestRefusalCloses(t *testing.T) {
	srv, _ := testHandler(t)
	for auth, wantClose := range map[string]bool{"": true, "Bearer aaaa-bbbb-cccc-dddd": true, "Bearer " + goodPW: false} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/a@example.test", strings.NewReader(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.Close != wantClose {
			t.Errorf("%q: %d, close %v", auth, resp.StatusCode, resp.Close)
		}
	}
}

// A signed-in client that stops reading a large answer holds its mailbox's place only until the
// answer's write deadline, not until it disconnects.
func TestStalledAnswerFreesItsPlace(t *testing.T) {
	defer func(d time.Duration) { answerWriteTimeout = d }(answerWriteTimeout)
	answerWriteTimeout = time.Second
	srv, _ := testHandler(t)
	h := srv.Config.Handler.(*Handler)
	big := bytes.Repeat([]byte("x"), 64<<20)
	h.mcp = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(big)
	})
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /mcp/a@example.test HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", goodPW, len(initialize), initialize)
	busy := func() bool {
		h.inFlight.mu.Lock()
		defer h.inFlight.mu.Unlock()
		return h.inFlight.n["a@example.test"] > 0
	}
	deadline := time.Now().Add(5 * time.Second)
	for !busy() {
		if time.Now().After(deadline) {
			t.Fatal("the request was never counted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	for busy() {
		if time.Since(start) > 4*time.Second {
			t.Fatal("the stalled answer still holds its place after 4 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
