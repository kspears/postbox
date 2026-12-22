package api

import (
	"crypto/tls"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// A draft whose attachment had content when it was opened, but which the mail server serves
// empty, is not saved: the copy would lose the attachment and take the place of one that has it.
// One that was empty all along is saved.
func TestSaveDraftRefusesEmptiedAttachment(t *testing.T) {
	deps := newDeps(t)
	var appended atomic.Int32
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case verb == "LIST":
			return "* LIST (\\Drafts) \"/\" Drafts\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return "* 1 FETCH (UID 7 BODYSTRUCTURE (\"application\" \"octet-stream\" NIL NIL NIL \"7bit\" 0 NIL NIL NIL NIL))\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODY.PEEK["):
			return "* 1 FETCH (UID 7 BODY[1] {0}\r\n)\r\n" + tag + " OK done\r\n", false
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
	save := func(size string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/drafts", strings.NewReader(
			`{"uid":7,"to":[],"cc":[],"bcc":[],"attachments":[{"folder":"Drafts","uid":7,"part":"1","name":"a","type":"application/octet-stream","size":`+size+`}]}`))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := save("161"); w.Code != 404 || errorCode(t, w) != errNotFound || appended.Load() != 0 {
		t.Errorf("emptied attachment: %d %s, %d copies written", w.Code, w.Body.String(), appended.Load())
	}
	if w := save("0"); appended.Load() != 1 {
		t.Errorf("empty attachment: %d %s, %d copies written, want 1", w.Code, w.Body.String(), appended.Load())
	}
}
