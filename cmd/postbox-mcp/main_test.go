package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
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
