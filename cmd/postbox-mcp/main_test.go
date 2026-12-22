package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mailmcp"
)

// Request headers, with the request line, are capped at 16 KiB, far under net/http's 1 MiB
// default: a bearer token and a few headers fit, a byte more than 16 KiB does not.
func TestHeaderLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	for size, want := range map[int]string{
		8 << 10: "200", 16 << 10: "200", 16<<10 + 1: "431", 20 << 10: "431", 32 << 10: "431",
	} {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		head := "POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\nX-Padding: "
		c.Write([]byte(head + strings.Repeat("a", size-len(head)-4) + "\r\n\r\n"))
		status, err := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if err != nil || !strings.HasPrefix(status, "HTTP/1.1 "+want) {
			t.Errorf("%d bytes of request line and headers: %q %v, want %s", size, status, err, want)
		}
	}
}

// A later request on a kept-alive connection may pass 16 KiB by what net/http read ahead
// counting toward the earlier one, at most 4 KiB: 16 KiB always passes, past 20 KiB never does.
func TestHeaderLimitKeptAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	for size, want := range map[int]string{16 << 10: "200", 20<<10 + 512: "431", 32 << 10: "431"} {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(c)
		c.Write([]byte("POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\nContent-Length: 0\r\n\r\n"))
		resp, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		head := "POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\nX-Padding: "
		c.Write([]byte(head + strings.Repeat("a", size-len(head)-4) + "\r\n\r\n"))
		status, err := r.ReadString('\n')
		c.Close()
		if err != nil || !strings.HasPrefix(status, "HTTP/1.1 "+want) {
			t.Errorf("a second request of %d bytes: %q %v, want %s", size, status, err, want)
		}
	}
}

// Past the cap on open connections, a new one waits, unanswered, and is served once another
// closes.
func TestConnectionCap(t *testing.T) {
	ln, err := listen("127.0.0.1:0", 2)
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	get := func(c net.Conn) chan string {
		got := make(chan string, 1)
		go func() {
			c.Write([]byte("GET /healthz HTTP/1.1\r\nHost: a\r\n\r\n"))
			status, _ := bufio.NewReader(c).ReadString('\n')
			got <- status
		}()
		return got
	}
	var open []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		open = append(open, c)
	}
	for _, c := range open[:2] {
		if status := <-get(c); !strings.HasPrefix(status, "HTTP/1.1 200") {
			t.Fatalf("within the cap: %q", status)
		}
	}
	third := get(open[2])
	select {
	case status := <-third:
		t.Fatalf("past the cap, answered: %q", status)
	case <-time.After(300 * time.Millisecond):
	}
	open[0].Close()
	select {
	case status := <-third:
		if !strings.HasPrefix(status, "HTTP/1.1 200") {
			t.Errorf("after one closed: %q", status)
		}
	case <-time.After(5 * time.Second):
		t.Error("past the cap, still waiting after one closed")
	}
}

// A request refused before sign-in, whose body has not come, is answered at once and its
// connection closed: net/http would otherwise read the rest of the body, up to 256 KiB, before
// it answers, and a client sending it slowly would hold a connection under the cap for as long
// as ReadTimeout. With the cap at 2 and two such requests trickling, a third client is served.
func TestRefusalClosesConnection(t *testing.T) {
	ctx := t.Context()
	clk := &clock.Clock{}
	pool := mail.NewPairPool(ctx, &mail.Server{IMAPAddr: "127.0.0.1:1"}, clk.Now, "postbox-mcp")
	h := mailmcp.NewHandler(ctx, mailmcp.Config{Folder: mailmcp.DefaultFolder}, pool, clk)
	ln, err := listen("127.0.0.1:0", 2)
	if err != nil {
		t.Fatal(err)
	}
	srv := newServer(h)
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	slow := func(head string) (net.Conn, chan string) {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.Write([]byte(head + "Content-Length: 100000\r\n\r\n0123456789"))
		got := make(chan string, 1)
		go func() {
			c.SetReadDeadline(time.Now().Add(10 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				got <- err.Error()
				return
			}
			io.Copy(io.Discard, resp.Body)
			// The server closes the connection: the next read ends at once.
			_, err = c.Read(make([]byte, 1))
			got <- fmt.Sprintf("%d close=%v %v", resp.StatusCode, resp.Close, err)
		}()
		return c, got
	}
	for name, head := range map[string]string{
		"no bearer":       "POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\n",
		"no app password": "POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\nAuthorization: Bearer short\r\n",
		"no mailbox":      "POST /mcp/ HTTP/1.1\r\nHost: a\r\n",
		"other path":      "POST /other HTTP/1.1\r\nHost: a\r\n",
		"health":          "POST /healthz HTTP/1.1\r\nHost: a\r\n",
		"method":          "PUT /mcp/a@example.test HTTP/1.1\r\nHost: a\r\n",
	} {
		start := time.Now()
		_, got := slow(head)
		if s := <-got; !strings.HasSuffix(s, " close=true EOF") || time.Since(start) > time.Second {
			t.Errorf("%s: %q after %v", name, s, time.Since(start))
		}
	}
	// Two trickling at once fill the cap; a third is served once they are answered.
	_, a := slow("POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\n")
	_, b := slow("POST /mcp/a@example.test HTTP/1.1\r\nHost: a\r\n")
	start := time.Now()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("GET /healthz HTTP/1.1\r\nHost: a\r\n\r\n"))
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	status, err := bufio.NewReader(c).ReadString('\n')
	if !strings.HasPrefix(status, "HTTP/1.1 200") || time.Since(start) > time.Second {
		t.Errorf("third client: %q %v after %v", status, err, time.Since(start))
	}
	<-a
	<-b
}
