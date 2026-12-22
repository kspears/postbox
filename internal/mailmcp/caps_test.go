package mailmcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
)

func TestClip(t *testing.T) {
	if got := clip("short", 10); got != "short" {
		t.Errorf("short: %q", got)
	}
	if got := clip(strings.Repeat("é", 5), 5); got != strings.Repeat("é", 5) {
		t.Errorf("exact: %q", got)
	}
	if got := clip(strings.Repeat("é", 6), 5); got != strings.Repeat("é", 5)+cutMark {
		t.Errorf("long: %q", got)
	}
	if got := clip("ab\xffcd", 3); got != "ab\xff"+cutMark {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

// hostile is a message whose sender set every header field as large as the mail server takes.
func hostile() pbmail.Message {
	many := func(n int) []pbmail.Person {
		out := make([]pbmail.Person, n)
		for i := range out {
			out[i] = pbmail.Person{Name: strings.Repeat("N", 5000), Email: strings.Repeat("e", 5000) + "@example.test"}
		}
		return out
	}
	m := pbmail.Message{
		Folder: "INBOX", UID: 7, From: many(3), To: many(500), Cc: many(500),
		Subject: strings.Repeat("Ü", 50_000), Attachments: make([]pbmail.Attachment, 500),
	}
	for i := range m.Attachments {
		m.Attachments[i] = pbmail.Attachment{Name: strings.Repeat("a", 5000), Type: strings.Repeat("t", 5000)}
	}
	return m
}

func checkPeople(t *testing.T, what string, ps []pbmail.Person, total int) {
	t.Helper()
	if len(ps) != maxPeople+1 || ps[maxPeople].Email != "" || !strings.Contains(ps[maxPeople].Name, "more") {
		t.Errorf("%s: %d people, last %+v", what, len(ps), ps[len(ps)-1])
	}
	for _, p := range ps[:maxPeople] {
		if utf8.RuneCountInString(p.Name) > maxName+3 || utf8.RuneCountInString(p.Email) > maxEmail+3 ||
			!strings.HasSuffix(p.Name, cutMark) || !strings.HasSuffix(p.Email, cutMark) {
			t.Errorf("%s: person not cut: %d %d", what, len(p.Name), len(p.Email))
		}
	}
}

// Header fields a sender controls are cut, visibly, in results and in log entries.
func TestHeaderCaps(t *testing.T) {
	m := hostile()
	o := messageHeaders(m)
	if utf8.RuneCountInString(o.Subject) > maxHeaderSubject+3 || !strings.HasSuffix(o.Subject, cutMark) {
		t.Errorf("subject: %d characters", utf8.RuneCountInString(o.Subject))
	}
	checkPeople(t, "to", o.To, 500)
	checkPeople(t, "cc", o.Cc, 500)
	if len(o.From) != 3 {
		t.Errorf("from: %d", len(o.From))
	}
	if len(o.Attachments) != maxAttachments+1 || !strings.Contains(o.Attachments[maxAttachments].Name, "more") ||
		!strings.HasSuffix(o.Attachments[0].Name, cutMark) || !strings.HasSuffix(o.Attachments[0].Type, cutMark) {
		t.Errorf("attachments: %d, first %q", len(o.Attachments), o.Attachments[0].Name[:10])
	}
	if b, _ := json.Marshal(o); len(b) > 64<<10 {
		t.Errorf("one message's headers are %d bytes", len(b))
	}

	c := pbmail.Conversation{ID: 7, UIDs: []imap.UID{7}, Subject: m.Subject, Participants: m.To, Date: time.Now()}
	co := conversationOut("INBOX", c, nil)
	if !strings.HasSuffix(co.Subject, cutMark) {
		t.Errorf("conversation subject not cut")
	}
	checkPeople(t, "participants", co.Participants, 500)

	e := newEntry(time.Now(), actMoved)
	e.describe(m)
	if utf8.RuneCountInString(e.Subject) > maxHeaderSubject+3 || utf8.RuneCountInString(e.Sender) > maxName+maxEmail+10 ||
		!strings.HasSuffix(e.Subject, cutMark) {
		t.Errorf("entry: subject %d, sender %d", len(e.Subject), len(e.Sender))
	}
	if line, _ := json.Marshal(e); len(line) > 4<<10 {
		t.Errorf("a log line is %d bytes", len(line))
	}
}

// A reply to everyone logs the subject and recipients it was given, cut; the draft keeps every
// recipient. activity cuts what older entries hold.
func TestDraftEntryCaps(t *testing.T) {
	m := hostile()
	d := compose.NewDraft(compose.Person{Email: "me@example.test"})
	d.Subject = "Re: " + m.Subject
	for _, p := range m.To {
		d.To = append(d.To, compose.Person{Name: p.Name, Email: p.Email})
	}
	e := newEntry(time.Now(), actDraftSaved)
	e.describeDraft(d)
	if len(d.To) != 500 {
		t.Errorf("the draft lost recipients: %d", len(d.To))
	}
	if !strings.HasSuffix(e.Subject, cutMark) || utf8.RuneCountInString(e.Subject) > maxHeaderSubject+3 {
		t.Errorf("subject: %d characters", utf8.RuneCountInString(e.Subject))
	}
	if !strings.Contains(e.Reason, "more") || utf8.RuneCountInString(e.Reason) > maxLogReason+3 {
		t.Errorf("reason: %d characters", utf8.RuneCountInString(e.Reason))
	}
	if line, _ := json.Marshal(e); len(line) > 4<<10 {
		t.Errorf("a log line is %d bytes", len(line))
	}

	old := entry{Subject: m.Subject, Sender: m.To[0].Email, Reason: "to " + strings.Repeat("x", 100_000),
		MessageID: strings.Repeat("i", 100_000) + "@example.test"}
	got := entryOut(old)
	if !strings.HasSuffix(got.Reason, cutMark) || utf8.RuneCountInString(got.Reason) > maxLogReason+3 ||
		!strings.HasSuffix(got.Subject, cutMark) || !strings.HasSuffix(got.Sender, cutMark) ||
		!strings.HasSuffix(got.MessageID, cutMark) || utf8.RuneCountInString(got.MessageID) > maxMessageID+3 {
		t.Errorf("activity: reason %d, subject %d, sender %d, message id %d", len(got.Reason), len(got.Subject), len(got.Sender), len(got.MessageID))
	}
	if short := entryOut(entry{Reason: msgServerAbsent}); short.Reason != msgServerAbsent {
		t.Errorf("a short reason changed: %q", short.Reason)
	}
}

// The entry after a list's first people gives their number only when the server knows it: the
// people the pool's limit counted, not those after a cut header.
func TestPeopleMore(t *testing.T) {
	ps := func(n int, cut bool) []pbmail.Person {
		out := make([]pbmail.Person, n)
		for i := range out {
			out[i] = pbmail.Person{Name: "P", Email: "p@example.test"}
		}
		if cut {
			out = append(out, pbmail.Person{Name: cutMark})
		}
		return out
	}
	for _, tc := range []struct {
		people []pbmail.Person
		left   int
		want   string // the last entry's name, "" for none
	}{
		{ps(5, false), 0, ""},
		{ps(20, false), 0, ""},
		{ps(25, false), 0, cutMark + " 5 more"},
		{ps(20, false), 80, cutMark + " 80 more"},
		{ps(20, true), 0, cutMark + " more"},
		{ps(3, true), 0, cutMark + " more"},
		{ps(20, true), 7, cutMark + " more"},
	} {
		out := peopleOut(tc.people, tc.left)
		last := out[len(out)-1]
		got := ""
		if last.Email == "" {
			got = last.Name
		}
		if got != tc.want || len(out) > maxPeople+1 {
			t.Errorf("%d people, %d left: %d out, last %q, want %q", len(tc.people), tc.left, len(out), got, tc.want)
		}
	}
}

// A logged subject over the limit is kept as the cut of its redacted text, so the cut splits
// no card number, code or link that activity would then fail to redact, and a subject within
// it as it is.
func TestLoggedSubjectCut(t *testing.T) {
	pad := func(n int) string { return strings.Repeat("x", n) }
	logged := func(subject string) []string {
		e := newEntry(time.Now(), actMoved)
		e.describe(pbmail.Message{Subject: subject})
		d := compose.NewDraft(compose.Person{Email: "me@example.test"})
		d.Subject = subject
		f := newEntry(time.Now(), actDraftSaved)
		f.describeDraft(d)
		return []string{e.Subject, f.Subject}
	}
	for subject, hidden := range map[string]string{
		pad(285) + " card 4111 1111 1111 1111 ok":                                               "4111",
		pad(285) + " 482913 is your code":                                                       "4829",
		"Reset " + pad(274) + " https://user:hunterpw@login.example/reset/a8f3k2m9x7q4w1z6b5n0": "hunter",
	} {
		for _, s := range logged(subject) {
			if out := subjectOut(s, false); strings.Contains(s, hidden) || strings.Contains(out, hidden) || !strings.HasSuffix(s, cutMark) {
				t.Errorf("logged %q, activity %q", s[270:], out[270:])
			}
		}
	}
	for _, s := range logged(pad(290) + "\u00a0" + strings.Repeat("z", 20)) {
		if !utf8.ValidString(s) {
			t.Errorf("not UTF-8: %q", s[280:])
		}
	}
	cjk := strings.Repeat("漢", 360)
	for _, s := range logged(cjk) {
		if want := strings.Repeat("漢", maxHeaderSubject) + cutMark; s != want {
			t.Errorf("CJK subject logged as %d characters", utf8.RuneCountInString(s))
		}
	}
	for _, s := range logged("Short " + pad(100)) {
		if s != "Short "+pad(100) {
			t.Errorf("short subject logged as %q", s)
		}
	}
}

// An attachment's name is redacted only up to 1,024 bytes, so 50 names of 1 MB cost about what
// 50 names of 1 KiB do, timed against each other so a loaded machine does not fail it; the
// result shows the start of that redaction, its end dropped as redactCut drops it.
func TestAttachmentNameRedactedShort(t *testing.T) {
	headers := func(name string) (messageOut, time.Duration) {
		var m pbmail.Message
		for range 50 {
			m.Attachments = append(m.Attachments, pbmail.Attachment{Name: name, Type: "application/octet-stream"})
		}
		start := time.Now()
		o := messageHeaders(m)
		return o, time.Since(start)
	}
	name := "é" + strings.Repeat("http://a(", (1<<20)/9)
	_, short := headers(name[:1024])
	o, long := headers(name)
	if long > 10*short+200*time.Millisecond {
		t.Errorf("50 names of 1 MB took %v, of 1 KiB %v", long, short)
	}
	want := clipCut(redactCut(firstBytes(name, maxNameRedacted), true), true, maxName, cutMark)
	if got := o.Attachments[0].Name; got != want || !strings.HasSuffix(got, cutMark) {
		t.Errorf("name %q, want %q", got, want)
	}
}
