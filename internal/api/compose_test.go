package api

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kspears/postbox/internal/compose"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
	"github.com/kspears/postbox/internal/outbox"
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

// draftsServer is a mail server with a Drafts folder: each draft's Message-ID by UID, starting
// with one at uid 7.
type draftsServer struct {
	mu     sync.Mutex
	drafts map[int]string
	// refuseRemoval has the server refuse to delete anything.
	refuseRemoval bool
	// onAppend, if set, runs before a new draft is stored.
	onAppend func()

	tag, message string
	left         int // bytes of the message being appended still to come
}

func (d *draftsServer) uids() []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.drafts))
}

func (d *draftsServer) respond(tag, verb, line string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.left > 0 {
		d.message += line + "\r\n"
		if d.left -= len(line) + 2; d.left > 0 {
			return "", false
		}
		if d.onAppend != nil {
			d.onAppend()
		}
		_, id, _ := strings.Cut(d.message, "Message-Id: ")
		id, _, _ = strings.Cut(id, "\r\n")
		uid := slices.Max(append(slices.Collect(maps.Keys(d.drafts)), 7)) + 1
		d.drafts[uid] = id
		return fmt.Sprintf("%s OK [APPENDUID 1 %d] done\r\n", d.tag, uid), false
	}
	switch {
	case line == "":
		return "", false
	case verb == "LIST":
		return "* LIST (\\Drafts) \"/\" Drafts\r\n" + tag + " OK done\r\n", false
	case verb == "SELECT":
		return fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n%s OK [READ-WRITE] done\r\n", len(d.drafts), tag), false
	case verb == "APPEND":
		d.tag, d.message = tag, ""
		d.left, _ = strconv.Atoi(strings.TrimRight(line[strings.LastIndex(line, "{")+1:], "+}"))
		return "+ go\r\n", false
	case strings.Contains(line, "HEADER.FIELDS"):
		first, _, _ := strings.Cut(strings.Fields(line)[3], ":")
		from, _ := strconv.Atoi(first)
		var out strings.Builder
		for i, uid := range slices.Sorted(maps.Keys(d.drafts)) {
			if uid >= from || i == len(d.drafts)-1 { // n:* always names the last message
				field := "Message-Id: " + d.drafts[uid] + "\r\n\r\n"
				fmt.Fprintf(&out, "* %d FETCH (UID %d BODY[HEADER.FIELDS (\"MESSAGE-ID\")]<0> {%d}\r\n%s)\r\n", i+1, uid, len(field), field)
			}
		}
		return out.String() + tag + " OK done\r\n", false
	case strings.Contains(line, "STORE") && d.refuseRemoval:
		return tag + " NO [SERVERBUG] internal error\r\n", false
	case strings.Contains(line, "UID EXPUNGE"):
		uid, _ := strconv.Atoi(strings.Fields(line)[3])
		delete(d.drafts, uid)
	}
	return tag + " OK\r\n", false
}

// draftsStack is a Postbox in front of a draftsServer, and post, which sends it a request.
func draftsStack(t *testing.T) (*draftsServer, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	settledSaves.at = map[string]map[string]time.Time{} // the tests share ids
	server := &draftsServer{drafts: map[int]string{7: "<first@example.test>"}}
	deps := newDeps(t)
	addr := mailtest.Listen(t, "* OK [CAPABILITY IMAP4rev1 UIDPLUS] ready\r\n", server.respond)
	deps.Mail = mail.NewPool(t.Context(), &mail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}, deps.Clock.Now)
	var err error
	if deps.Outbox, err = outbox.New(t.Context(), deps.Store, deps.Mail, deps.Submit, deps.Addresses); err != nil {
		t.Fatal(err)
	}
	cookie, _, err := deps.Sessions.Create(t.Context(), "a@example.test", sessionPassword, session.Password, false)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(dist, deps)
	return server, func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
}

const (
	saveID  = "0b0e8a4e-6a59-4c5e-9a55-0d6f3c1f7a01"
	otherID = "0b0e8a4e-6a59-4c5e-9a55-0d6f3c1f7a02"
)

func draftBody(save string, uid int) string {
	return fmt.Sprintf(`{"save":%q,"uid":%d,"to":[{"email":"c@example.test"}],"text":"x","attachments":[{"name":"a.txt","type":"text/plain","data":"aGk="}]}`, save, uid)
}

// A save that failed after it stored the draft is found by its id, with its files, and the copy
// it replaced goes then.
func TestSaveThatFailedLateIsFound(t *testing.T) {
	server, do := draftsStack(t)
	server.refuseRemoval = true
	if w := do("POST", "/api/drafts", draftBody(saveID, 7)); w.Code != 500 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if got := server.uids(); !slices.Equal(got, []int{7, 8}) {
		t.Fatalf("drafts %v after the failed save", got)
	}
	server.mu.Lock()
	server.refuseRemoval = false
	server.mu.Unlock()
	w := do("POST", "/api/drafts/find", draftBody(saveID, 7))
	var found struct {
		UID         int
		Attachments []compose.Attachment
	}
	if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || w.Code != 200 || found.UID != 8 {
		t.Fatalf("find: %d %s", w.Code, w.Body)
	}
	if a := found.Attachments; len(a) != 1 || a[0].Folder != "Drafts" || a[0].UID != 8 || a[0].Part != "2" {
		t.Errorf("files %+v", a)
	}
	if got := server.uids(); !slices.Equal(got, []int{8}) {
		t.Errorf("drafts %v once found", got)
	}
}

// A save that stored nothing leaves the draft as it was, and so does one whose place another
// composer's copy of the same draft has taken: neither is touched.
func TestSaveThatStoredNothing(t *testing.T) {
	server, do := draftsStack(t)
	server.drafts[8] = "<" + otherID + "@example.test>"
	w := do("POST", "/api/drafts/find", draftBody(saveID, 7))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"uid":0`) {
		t.Errorf("find: %d %s", w.Code, w.Body)
	}
	if got := server.uids(); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("drafts %v", got)
	}
	if w := do("POST", "/api/drafts/find", draftBody("*", 7)); w.Code != 400 {
		t.Errorf("find with a bad id: %d %s", w.Code, w.Body)
	}
}

// A request that arrives twice saves or sends once.
func TestRepeatedRequestCountsOnce(t *testing.T) {
	for _, path := range []string{"/api/drafts", "/api/send"} {
		t.Run(path, func(t *testing.T) {
			server, do := draftsStack(t)
			first, second := do("POST", path, draftBody(saveID, 7)), do("POST", path, draftBody(saveID, 7))
			if first.Code != 200 || second.Code != 200 {
				t.Fatalf("%d %s, then %d %s", first.Code, first.Body, second.Code, second.Body)
			}
			if got := server.uids(); !slices.Equal(got, []int{8}) {
				t.Errorf("drafts %v", got)
			}
			if path == "/api/send" {
				if first.Body.String() != second.Body.String() || !strings.Contains(first.Body.String(), saveID) {
					t.Errorf("sends %s and %s", first.Body, second.Body)
				}
				if w := do("POST", "/api/send/undo", `{"id":"`+saveID+`"}`); w.Code != 200 {
					t.Errorf("undo: %d %s", w.Code, w.Body)
				}
			}
		})
	}
}

// Asked about a send while the request is still at work, Postbox answers once it is done.
func TestStatusWaitsForTheSend(t *testing.T) {
	server, do := draftsStack(t)
	status := make(chan int, 1)
	server.onAppend = func() {
		go func() { status <- do("GET", "/api/send?id="+saveID, "").Code }()
		select {
		case code := <-status:
			t.Errorf("answered %d while the message was being saved", code)
			status <- code
		case <-time.After(200 * time.Millisecond):
		}
	}
	if w := do("POST", "/api/send", draftBody(saveID, 7)); w.Code != http.StatusOK {
		t.Fatalf("send: %d %s", w.Code, w.Body)
	}
	if code := <-status; code != http.StatusOK {
		t.Errorf("status: %d", code)
	}
	do("POST", "/api/send/undo", `{"id":"`+saveID+`"}`)
}

// A request that arrives after the composer was told it had not, or after its send was undone or
// its outcome dismissed, is refused: the message may have been saved or sent again since.
func TestLateRequestIsRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		path  string
		first [][3]string // requests answered before it
	}{
		"save, after find":       {"/api/drafts", [][3]string{{"POST", "/api/drafts/find", draftBody(saveID, 7)}}},
		"send, after its status": {"/api/send", [][3]string{{"GET", "/api/send?id=" + saveID, ""}}},
		"send, after undo": {"/api/send", [][3]string{
			{"POST", "/api/send", draftBody(saveID, 7)}, {"POST", "/api/send/undo", `{"id":"` + saveID + `"}`}}},
		"send, after its notice": {"/api/send", [][3]string{{"POST", "/api/notices/dismiss", `{"id":"` + saveID + `"}`}}},
	} {
		t.Run(name, func(t *testing.T) {
			server, do := draftsStack(t)
			for _, r := range tt.first {
				do(r[0], r[1], r[2])
			}
			before := server.uids()
			if w := do("POST", tt.path, draftBody(saveID, 7)); w.Code != 409 {
				t.Errorf("late request: %d %s", w.Code, w.Body)
			}
			if got := server.uids(); !slices.Equal(got, before) {
				t.Errorf("drafts %v, were %v", got, before)
			}
			if w := do("POST", "/api/drafts", draftBody(otherID, before[0])); w.Code != 200 {
				t.Errorf("the next save: %d %s", w.Code, w.Body)
			}
		})
	}
}

// A page left open from another account changes nothing in the one signed in now.
func TestDraftOfAnotherAccountIsRefused(t *testing.T) {
	server, do := draftsStack(t)
	body := strings.Replace(draftBody(saveID, 7), "{", `{"account":"b@example.test",`, 1)
	for _, path := range []string{"/api/drafts", "/api/send", "/api/drafts/find", "/api/drafts/discard"} {
		if w := do("POST", path, body); w.Code != 400 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if got := server.uids(); !slices.Equal(got, []int{7}) {
		t.Errorf("drafts %v", got)
	}
	if w := do("POST", "/api/drafts", strings.Replace(body, "b@", "a@", 1)); w.Code != 200 {
		t.Errorf("own account: %d %s", w.Code, w.Body)
	}
}
