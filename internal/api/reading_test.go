package api

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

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
