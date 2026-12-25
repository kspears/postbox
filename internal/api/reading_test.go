package api

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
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
		deps := newDeps(t)
		addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
			answer := ""
			switch {
			case verb == "SELECT":
				answer = "* 1 EXISTS\r\n"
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
		r := httptest.NewRequest("GET", "/api/conversation?folder=INBOX&id=7", nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		NewHandler(dist, deps).ServeHTTP(w, r)
		if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `"subject":"Hi"`) || strings.Contains(body, `"unreadable":true`) != want {
			t.Errorf("%s: %d %s", structure, w.Code, body)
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
