package api

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// When the mail server fails or goes away partway through a file, the browser must not take
// what came for the whole file. A file with a fault in its encoding still downloads, up to it.
func TestAttachmentCutOff(t *testing.T) {
	tests := []struct {
		name, content string
		missing       int    // bytes announced but never sent
		status        string // the server's word on the fetch
		want          string
		whole         bool
	}{
		{"whole", "SGVsbG8=", 0, "OK", "Hello", true},
		{"a footer after the end", "SGVsbG8=\r\n____\r\nA list", 0, "OK", "Hello", true},
		{"padding left out", "SGVsbG8hSGk", 0, "OK", "Hello!", true},
		{"cut off", "SGVsbG8h", 72, "", "", false},
		{"failed", "SGVsbG8h", 0, "NO", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := newDeps(t)
			size := len(tt.content) + tt.missing
			addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, _, line string) (string, bool) {
				switch {
				case strings.Contains(line, "BODYSTRUCTURE"):
					return fmt.Sprintf(`* 1 FETCH (UID 7 BODYSTRUCTURE ("image" "png" ("name" "a.png") NIL NIL "base64" %d NIL NIL NIL NIL))`+"\r\n%s OK done\r\n", size, tag), false
				case strings.Contains(line, "BODY.PEEK[1]"):
					reply := fmt.Sprintf("* 1 FETCH (UID 7 BODY[1] {%d}\r\n%s", size, tt.content)
					if tt.missing > 0 {
						return reply, true
					}
					return reply + ")\r\n" + tag + " " + tt.status + " done\r\n", false
				}
				return tag + " OK\r\n", false
			})
			deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
			cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(NewHandler(dist, deps))
			defer srv.Close()
			r, err := http.NewRequest("GET", srv.URL+"/api/attachment?folder=INBOX&uid=7&part=1", nil)
			if err != nil {
				t.Fatal(err)
			}
			r.AddCookie(cookie)
			var body []byte
			resp, err := srv.Client().Do(r)
			if err == nil {
				defer resp.Body.Close()
				body, err = io.ReadAll(resp.Body)
			}
			if whole := err == nil && resp.StatusCode == 200; whole != tt.whole || whole && string(body) != tt.want {
				t.Errorf("complete answer: %v, %q, %v", whole, body, err)
			}
		})
	}
}

// The app tells a message whose structure cannot be read from one with nothing in it.
func TestUnreadableMessage(t *testing.T) {
	for structure, want := range map[string]bool{
		`("text" 5)`: true,
		`("application" "pdf" NIL NIL NIL "7bit" 5 NIL NIL NIL NIL)`: false,
	} {
		var logins, whole atomic.Int32
		deps := newDeps(t)
		addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
			answer := ""
			switch {
			case verb == "LOGIN" || verb == "AUTHENTICATE":
				logins.Add(1)
			case verb == "SELECT":
				answer = "* 1 EXISTS\r\n"
			case strings.Contains(line, "BODY.PEEK[]"):
				whole.Add(1)
			case strings.Contains(line, " THREAD "):
				answer = "* THREAD (7)\r\n"
			case strings.Contains(line, "BODYSTRUCTURE"):
				answer = "* 1 FETCH (UID 7 ENVELOPE (NIL \"Hi\" NIL NIL NIL NIL NIL NIL NIL NIL) BODYSTRUCTURE " + structure + ")\r\n"
			case strings.Contains(line, "RFC822.SIZE"):
				answer = "* 1 FETCH (UID 7 FLAGS () RFC822.SIZE 50 INTERNALDATE \"16-Dec-2026 10:00:00 +0000\")\r\n"
			}
			return answer + tag + " OK\r\n", false
		})
		deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
		cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
		if err != nil {
			t.Fatal(err)
		}
		h := NewHandler(dist, deps)
		get := func(path string) (int, string) {
			r := httptest.NewRequest("GET", path, nil)
			r.AddCookie(cookie)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Code, w.Body.String()
		}
		if code, body := get("/api/conversation?folder=INBOX&id=7"); code != http.StatusOK || !strings.Contains(body, `"subject":"Hi"`) || strings.Contains(body, `"unreadable":true`) != want {
			t.Errorf("%s: %d %s", structure, code, body)
		}
		if !want {
			continue
		}
		for _, mode := range []string{"forward", "draft"} {
			if code, body := get("/api/compose?folder=INBOX&uid=7&mode=" + mode); code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d %s", mode, code, body)
			}
		}
		// Neither costs the connection, or reads the message.
		if logins.Load() != 1 || whole.Load() != 0 {
			t.Errorf("%d logins, %d whole messages fetched", logins.Load(), whole.Load())
		}
	}
}

func TestFromAppFrame(t *testing.T) {
	tests := []struct {
		name       string
		dest, site string
		want       bool
	}{
		{"no Fetch Metadata", "", "", true},
		{"the app's own iframe", "iframe", "same-origin", true},
		{"top-level navigation", "document", "cross-site", false},
		{"iframe of another site", "iframe", "cross-site", false},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("GET", "/api/body", nil)
		if tt.dest != "" {
			r.Header.Set("Sec-Fetch-Dest", tt.dest)
			r.Header.Set("Sec-Fetch-Site", tt.site)
		}
		if got := fromAppFrame(r); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}
