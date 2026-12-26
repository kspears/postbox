package mailmcp

import (
	"encoding/json"
	"fmt"
	"slices"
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
	if got := clip("ab\xffcd", 3); got != "ab\ufffd"+cutMark {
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

// headerBytes is the bytes msgs' headers take in a result.
func headerBytes(msgs []messageOut) int {
	total := 0
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		total += len(b) + 1
	}
	return total
}

// kept is the messages keepHeaders keeps of msgs, read in folder INBOX.
func kept(msgs []messageOut) []messageOut {
	var out []messageOut
	for i, k := range keepHeaders("INBOX", msgs) {
		if k {
			out = append(out, msgs[i])
		}
	}
	return out
}

// withUIDs is msgs with uids 1, 2, … in order.
func withUIDs(msgs []messageOut) []messageOut {
	out := slices.Clone(msgs)
	for i := range out {
		out[i].UID = imap.UID(i + 1)
	}
	return out
}

// A conversation's messages are kept from the last to arrive while their headers fit
// maxAnswerHeaders, the owner's replies from Sent always; the folder's last message is kept
// whatever its size. Ordinary mail is nowhere near the limit.
func TestKeepHeaders(t *testing.T) {
	wide := strings.Repeat("😀", 400)
	person := pbmail.Person{Name: wide, Email: wide}
	people := slices.Repeat([]pbmail.Person{person}, maxPeople+5)
	attachments := slices.Repeat([]pbmail.Attachment{{Name: wide, Type: wide, Size: 1}}, maxAttachments+5)
	hostile := messageHeaders(pbmail.Message{Folder: "INBOX", Subject: wide, From: people, To: people, Cc: people, Attachments: attachments})
	small := messageHeaders(pbmail.Message{Folder: "INBOX", Subject: "Hi", From: []pbmail.Person{{Name: "A", Email: "a@example.org"}}})
	t.Logf("a hostile message's headers: %d KB", headerBytes([]messageOut{hostile})>>10)

	msgs := withUIDs(slices.Repeat([]messageOut{hostile}, maxConversationMessages))
	got := kept(msgs)
	if n := len(got); n == 0 || got[0].UID != imap.UID(len(msgs)-n+1) || headerBytes(got) > maxAnswerHeaders || headerBytes(msgs[len(msgs)-n-1:]) <= maxAnswerHeaders {
		t.Errorf("kept %d of %d hostile messages, %d bytes", n, len(msgs), headerBytes(got))
	}
	// Order by date does not matter: an old message dated in the future is left out before the
	// last to arrive, which comes first in the result.
	reordered := slices.Clone(msgs)
	reordered[0], reordered[len(reordered)-1] = reordered[len(reordered)-1], reordered[0]
	if got := kept(reordered); !slices.ContainsFunc(got, func(m messageOut) bool { return m.UID == 100 }) || slices.ContainsFunc(got, func(m messageOut) bool { return m.UID == 1 }) {
		t.Errorf("kept by position, not arrival: %d messages", len(got))
	}
	// The last to arrive is kept even past the limit on its own, and with it nothing older.
	huge := hostile
	huge.Attachments = slices.Repeat(hostile.Attachments, 20)
	if got := kept(withUIDs([]messageOut{small, small, huge})); len(got) != 1 || got[0].UID != 3 {
		t.Errorf("kept %d behind a newest message past the limit, want it alone", len(got))
	}
	if got := kept([]messageOut{huge}); len(got) != 1 {
		t.Errorf("a read by uid of a message past the limit kept %d", len(got))
	}
	// The owner's replies from Sent come after the folder's last message and before its others,
	// within the same budget: hostile folder messages cannot push them out, and large replies
	// cannot pass the budget.
	reply := hostile
	reply.Folder = "Sent"
	smallReply := small
	smallReply.Folder = "Sent"
	got = kept(append(withUIDs(slices.Repeat([]messageOut{hostile}, 10)), withUIDs(slices.Repeat([]messageOut{smallReply}, 5))...))
	if replies := slices.DeleteFunc(slices.Clone(got), func(m messageOut) bool { return m.Folder != "Sent" }); len(replies) != 5 || !slices.ContainsFunc(got, func(m messageOut) bool { return m.Folder == "INBOX" && m.UID == 10 }) {
		t.Errorf("small replies beside hostile messages: kept %d replies of 5", len(replies))
	}
	got = kept(append(withUIDs(slices.Repeat([]messageOut{hostile}, 3)), withUIDs(slices.Repeat([]messageOut{reply}, 10))...))
	if headerBytes(got) > maxAnswerHeaders || len(got) < 2 || got[0].Folder != "INBOX" || got[0].UID != 3 ||
		slices.ContainsFunc(got[1:], func(m messageOut) bool { return m.Folder == "INBOX" }) || got[1].UID != imap.UID(10-len(got)+2) {
		t.Errorf("large replies: kept %d, %d bytes", len(got), headerBytes(got))
	}

	// A busy thread: 100 replies, each to 8 people and copied to 4, with two attachments.
	var to, cc []pbmail.Person
	for i := range 8 {
		to = append(to, pbmail.Person{Name: fmt.Sprintf("Colleague Number%d", i), Email: fmt.Sprintf("colleague.number%d@example-company.com", i)})
	}
	cc = to[:4]
	ordinary := messageHeaders(pbmail.Message{
		Folder: "INBOX", Subject: "Re: Re: Q3 planning: agenda, budget figures and the offsite schedule",
		From: to[:1], To: to, Cc: cc, Date: time.Now(),
		Attachments: []pbmail.Attachment{{Name: "Q3 budget v4 (final).xlsx", Type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Size: 48213}, {Name: "agenda.pdf", Type: "application/pdf", Size: 91234}},
	})
	thread := withUIDs(slices.Repeat([]messageOut{ordinary}, maxConversationMessages))
	t.Logf("an ordinary message's headers: %d bytes; a 100-message thread: %d KB", headerBytes(thread[:1]), headerBytes(thread)>>10)
	if n := len(kept(thread)); n != len(thread) {
		t.Errorf("an ordinary thread kept %d of %d", n, len(thread))
	}
}
