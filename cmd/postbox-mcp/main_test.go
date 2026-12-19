package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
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
