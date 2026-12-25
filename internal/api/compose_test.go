package api

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/session"
)

// serveMessage is a mail server holding one message, uid 7, with what Dovecot answers for its
// structure and for its first part.
func serveMessage(t *testing.T, deps *Deps, raw, structure, text string) {
	t.Helper()
	header, _, _ := strings.Cut(raw, "\r\n\r\n")
	header += "\r\n\r\n"
	header = header[:min(len(header), 1<<20)]
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		answer := func(items string) (string, bool) {
			return "* 1 FETCH (UID 7 " + items + ")\r\n" + tag + " OK done\r\n", false
		}
		switch {
		case verb == "LIST":
			return "* LIST (\\Drafts) \"/\" Drafts\r\n" + tag + " OK done\r\n", false
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return answer("BODYSTRUCTURE " + structure)
		case strings.Contains(line, "BODY.PEEK[HEADER]"):
			items := fmt.Sprintf("BODY[HEADER]<0> {%d}\r\n%s BODY[1]<0> {%d}\r\n%s", len(header), header, len(text), text)
			if strings.Contains(line, "BODY.PEEK[]") {
				items += fmt.Sprintf(" BODY[] {%d}\r\n%s", len(raw), raw)
			}
			return answer(items)
		case strings.Contains(line, "BODY.PEEK[1]"):
			return answer("BODY[1] NIL")
		}
		return tag + " OK\r\n", false
	})
	deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
}

// A forward and an opened draft list the files the mail server lists, with its part numbers. When
// its structure does not account for all of the message, neither opens, and a reply still does.
func TestComposerListsTheServersParts(t *testing.T) {
	const (
		header = "From: Bob <bob@example.test>\r\nTo: a@example.test\r\nSubject: Plans\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: Multipart/Mixed (note); boundary=b\r\n\r\n"
		text = "--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n"
		file = "--b\r\nContent-Type: application/pdf; name=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n"
		end  = "--b--\r\n"
	)
	structure := func(files int) string {
		return `(("text" "plain" NIL NIL NIL "7bit" 5 0 NIL NIL NIL NIL)` +
			strings.Repeat(`("application" "pdf" ("name" "a.pdf") NIL NIL "base64" 8 NIL NIL NIL NIL)`, files) + ` "mixed" ("boundary" "b") NIL NIL NIL)`
	}
	for name, tt := range map[string]struct {
		raw   string
		files int // that the server lists
		clear bool
	}{
		"every file listed":         {header + text + file + file + end, 2, true},
		"a file after the last":     {header + text + file + end + file + end, 1, false},
		"a file before the first":   {header + strings.Replace(file, "--b", "--x", 1) + text + file + end, 1, false},
		"a file the server emptied": {header + text + strings.Replace(file, "\r\n\r\n", "\r\n", 1) + end, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			deps := newDeps(t)
			serveMessage(t, &deps, tt.raw, structure(tt.files), "Hello")
			cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandler(dist, deps)
			for _, mode := range []string{"reply", "replyAll", "forward", "draft"} {
				r := httptest.NewRequest("GET", "/api/compose?mode="+mode+"&folder=INBOX&uid=7", nil)
				r.AddCookie(cookie)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				reply := strings.HasPrefix(mode, "reply")
				if !tt.clear && !reply {
					if w.Code != 422 || errorCode(t, w) != errPartsUnclear {
						t.Errorf("%s: %d %s", mode, w.Code, w.Body)
					}
					continue
				}
				var view struct{ Draft compose.Draft }
				if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != 200 {
					t.Fatalf("%s: %d %s", mode, w.Code, w.Body)
				}
				if !strings.Contains(view.Draft.Text, "Hello") {
					t.Errorf("%s: text %q", mode, view.Draft.Text)
				}
				want := 0
				if !reply {
					want = tt.files
				}
				if len(view.Draft.Attachments) != want {
					t.Fatalf("%s: %+v", mode, view.Draft.Attachments)
				}
				for i, a := range view.Draft.Attachments {
					if a.Folder != "INBOX" || a.UID != 7 || a.Part != fmt.Sprint(i+2) || a.Name != "a.pdf" || a.Type != "application/pdf" {
						t.Errorf("%s: %+v", mode, a)
					}
				}
			}
		})
	}
}

// A header of any length costs no more than its first megabyte: a reply works from that, and a
// forward or a draft, which could lose recipients, is refused.
func TestComposerBoundsTheHeader(t *testing.T) {
	deps := newDeps(t)
	raw := "From: Bob <bob@example.test>\r\nSubject: Plans\r\n" + strings.Repeat("X-A: b\r\n", 200_000) + "\r\nHello"
	serveMessage(t, &deps, raw, `("text" "plain" NIL NIL NIL "7bit" 5 1 NIL NIL NIL NIL)`, "Hello")
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[string]int{"reply": 200, "forward": 422, "draft": 422} {
		r := httptest.NewRequest("GET", "/api/compose?mode="+mode+"&folder=INBOX&uid=7", nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		NewHandler(dist, deps).ServeHTTP(w, r)
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "Re: Plans") {
			t.Errorf("%s: %d %.200s", mode, w.Code, w.Body)
		}
	}
}

// A forward shows text up to a fault, as a mailing list's footer after base64 text, unless a file
// could be in what is left out. A draft saved again would lose either.
func TestComposerRefusesTextHidingAFile(t *testing.T) {
	for name, tt := range map[string]struct {
		after   string
		forward int
	}{
		"a footer": {"-- \r\nThe list\r\n", 200},
		"a file":   {"--B\r\nContent-Type: application/pdf; name=a.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n", 422},
	} {
		t.Run(name, func(t *testing.T) {
			deps := newDeps(t)
			text := "SGVsbG8=\r\n" + tt.after
			raw := "Subject: Plans\r\nMIME-Version: 1.0\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\n" + text
			serveMessage(t, &deps, raw, fmt.Sprintf(`("text" "plain" NIL NIL NIL "base64" %d 3 NIL NIL NIL NIL)`, len(text)), text)
			cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
			if err != nil {
				t.Fatal(err)
			}
			for mode, want := range map[string]int{"reply": 200, "forward": tt.forward, "draft": 422} {
				r := httptest.NewRequest("GET", "/api/compose?mode="+mode+"&folder=INBOX&uid=7", nil)
				r.AddCookie(cookie)
				w := httptest.NewRecorder()
				NewHandler(dist, deps).ServeHTTP(w, r)
				if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "Hello") {
					t.Errorf("%s: %d %s", mode, w.Code, w.Body)
				}
			}
		})
	}
}

// A part the server gives no content for is not saved as an empty file.
func TestMissingPartIsNotSaved(t *testing.T) {
	deps := newDeps(t)
	serveMessage(t, &deps, "Subject: x\r\n\r\n", `("application" "pdf" ("name" "a.pdf") NIL NIL "base64" 8 NIL NIL NIL NIL)`, "")
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/drafts", strings.NewReader(`{"attachments":[{"folder":"INBOX","uid":7,"part":"1","name":"a.pdf"}]}`))
	r.Header.Set("Origin", origin)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	NewHandler(dist, deps).ServeHTTP(w, r)
	if w.Code != 404 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// A draft with more files than the mail server can tell apart is neither saved nor sent: nothing is
// written, so the copy it would replace stays.
func TestTooManyFilesAreRefused(t *testing.T) {
	deps := newDeps(t)
	wrote := make(chan string, 10)
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		if verb == "APPEND" || verb == "UID" || verb == "EXPUNGE" {
			wrote <- line
		}
		return tag + " OK\r\n", false
	})
	deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	files := strings.Repeat(`{"folder":"Drafts","uid":7,"part":"2","name":"a.pdf"},`, 10_000)
	body := `{"uid":7,"to":[{"email":"c@example.test"}],"attachments":[` + strings.TrimSuffix(files, ",") + `]}`
	for _, path := range []string{"/api/drafts", "/api/send"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		NewHandler(dist, deps).ServeHTTP(w, r)
		if w.Code != 422 || errorCode(t, w) != errTooManyFiles {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if len(wrote) > 0 {
		t.Errorf("the mail server was asked: %s", <-wrote)
	}
}

// An attachment that names no part is not a file that can be saved or sent.
func TestAttachmentWithoutPartIsRefused(t *testing.T) {
	deps := newDeps(t)
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/drafts", "/api/send"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"to":[{"email":"c@example.test"}],"attachments":[{"folder":"INBOX","uid":7,"name":"a.pdf"}]}`))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		NewHandler(dist, deps).ServeHTTP(w, r)
		if w.Code != 400 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}
