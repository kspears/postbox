package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kspears/postbox/internal/session"
	"github.com/kspears/postbox/internal/store"
)

// A draft with an attachment from a message nested 100 levels deep, however shallow that
// attachment is, is neither saved nor sent: it is refused, with its own error, before the mail
// server is asked for anything. Without those attachments, and from a message one level less
// deep, it goes ahead (here to a mail server that does not answer).
func TestNestedTooDeepIsRefused(t *testing.T) {
	const account = "a@example.test"
	deps := newDeps(t)
	h := NewHandler(dist, deps)
	cookie, _, err := deps.Sessions.Create(t.Context(), account, "pw", session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body any) (int, string) {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, errorCode(t, w)
	}
	for _, depth := range []int{99, 100} {
		var raw strings.Builder
		raw.WriteString("From: b@example.test\r\nTo: b@example.test\r\nMIME-Version: 1.0\r\n")
		for i := range depth {
			fmt.Fprintf(&raw, "Content-Type: multipart/mixed; boundary=b%03d\r\n\r\n--b%03d\r\n", i, i)
			if i == 0 {
				raw.WriteString("Content-Type: application/pdf; name=shallow.pdf\r\n\r\nx\r\n--b000\r\n")
			}
		}
		raw.WriteString("Content-Type: application/pdf; name=deep.pdf\r\n\r\nx\r\n")
		for i := depth - 1; i >= 0; i-- {
			fmt.Fprintf(&raw, "--b%03d--\r\n", i)
		}
		for _, mode := range []string{"forward", "draft"} {
			d, err := opened([]byte(raw.String()), mode, "INBOX", 7, []store.Identity{{Email: account}})
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Attachments) != 2 {
				t.Fatalf("%d levels, %s: %+v", depth, mode, d.Attachments)
			}
			d.To = people([]store.Identity{{Email: "c@example.test"}})
			files := d.Attachments
			for _, path := range []string{"/api/drafts", "/api/send"} {
				for n, kept := range map[string]int{"both": 2, "the shallow one": 1, "neither": 0} {
					d.Attachments = files[:kept]
					status, code := post(path, d)
					wantStatus, wantCode := 503, errUnreachable
					if depth >= 100 && kept > 0 {
						wantStatus, wantCode = 422, errNestedTooDeep
					}
					if status != wantStatus || code != wantCode {
						t.Errorf("%d levels, %s, %s with %s: %d %s, want %d %s", depth, mode, path, n, status, code, wantStatus, wantCode)
					}
				}
			}
		}
	}
}
