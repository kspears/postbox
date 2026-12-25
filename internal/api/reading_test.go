package api

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// When the mail server goes away partway through a file, the browser must not take what came
// for the whole file.
func TestCutOffAttachmentIsNotWhole(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
	}{{"all of it", 8}, {"cut off", 80}} {
		t.Run(tt.name, func(t *testing.T) {
			deps := newDeps(t)
			addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, _, line string) (string, bool) {
				switch {
				case strings.Contains(line, "BODYSTRUCTURE"):
					return `* 1 FETCH (UID 7 BODYSTRUCTURE ("image" "png" ("name" "a.png") NIL NIL "base64" 8 NIL NIL NIL NIL))` + "\r\n" + tag + " OK done\r\n", false
				case strings.Contains(line, "BODY.PEEK[1]"):
					return fmt.Sprintf("* 1 FETCH (UID 7 BODY[1] {%d}\r\nSGVsbG8=)\r\n%s OK done\r\n", tt.size, tag), tt.size > 8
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
			if whole := err == nil && resp.StatusCode == 200; whole != (tt.size == 8) {
				t.Errorf("whole file: %v (%q, %v)", whole, body, err)
			}
			if tt.size == 8 && string(body) != "Hello" {
				t.Errorf("got %q", body)
			}
		})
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
