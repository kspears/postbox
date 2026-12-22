package api

import (
	"crypto/tls"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// A draft is not saved when the mail server serves less of an attachment than it held when the
// draft was opened: the copy would lose content and take the place of one that has it.
func TestSaveDraftRefusesLostContent(t *testing.T) {
	deps := newDeps(t)
	var served atomic.Pointer[string]
	var appended atomic.Int32
	deepest := strings.TrimSuffix(strings.Repeat("1.", 99), ".")
	single := `("application" "octet-stream" NIL NIL NIL "7bit" 5 NIL NIL NIL NIL)`
	nested := single
	for range 99 {
		nested = `(` + nested + ` "mixed" NIL NIL NIL NIL)`
	}
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "SELECT":
			return "* 2 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case verb == "LIST":
			return "* LIST (\\Drafts) \"/\" Drafts\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "FETCH 8") && strings.Contains(line, "BODYSTRUCTURE"):
			return "* 2 FETCH (UID 8 BODYSTRUCTURE " + nested + ")\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return "* 1 FETCH (UID 7 BODYSTRUCTURE " + single + ")\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODY.PEEK["):
			_, part, _ := strings.Cut(line, "BODY.PEEK[")
			part, _, _ = strings.Cut(part, "]")
			body, uid := *served.Load(), 7
			if strings.Contains(line, "FETCH 8") {
				uid = 8
			}
			return fmt.Sprintf("* %d FETCH (UID %d BODY[%s] {%d}\r\n%s)\r\n%s OK done\r\n", uid-6, uid, part, len(body), body, tag), false
		case verb == "APPEND":
			appended.Add(1)
			return tag + " NO not in this test\r\n", false
		}
		return tag + " OK\r\n", false
	})
	deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(dist, deps)
	at := func(uid int, part string, size int) string {
		return fmt.Sprintf(`{"folder":"Drafts","uid":%d,"part":"%s","name":"a","type":"application/octet-stream","size":%d}`, uid, part, size)
	}
	for _, c := range []struct {
		name, served, attachments string
		saved                     bool
	}{
		{"emptied", "", at(7, "1", 161), false},
		{"empty all along", "", at(7, "1", 0), true},
		{"shorter, at an ordinary depth", "hello", at(7, "1", 6), true},
		{"whole, at the last level", "hello", at(8, deepest, 5), true},
		{"shorter, at the last level", "hello", at(8, deepest, 6), false},
		{"shorter, beside one at the last level", "hello", at(7, "1", 6) + "," + at(8, deepest, 5), false},
	} {
		served.Store(&c.served)
		appended.Store(0)
		r := httptest.NewRequest("POST", "/api/drafts", strings.NewReader(`{"uid":7,"to":[],"cc":[],"bcc":[],"attachments":[`+c.attachments+`]}`))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if saved := appended.Load() == 1; saved != c.saved || !c.saved && (w.Code != 404 || errorCode(t, w) != errNotFound) {
			t.Errorf("%s: %d %s, copy written %v, want %v", c.name, w.Code, w.Body.String(), saved, c.saved)
		}
	}
}
