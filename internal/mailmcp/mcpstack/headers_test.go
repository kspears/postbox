//go:build stacktest

package mcpstack

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// The list and a conversation read a message's header fields from dovecot's ENVELOPE when the
// header is at most 32 KB, from the fields themselves up to 1 MB, and from the header's first
// 32 KB past that (internal/mail/headline.go). These tests run old and new over the same
// messages in the real server.

// parityHeaders vary the encodings, folding, duplicates, dates and address syntax a list shows.
var parityHeaders = []string{
	"From: Alice <alice@example.org>\r\nSubject: Plain\r\nMessage-ID: <a1@example.org>\r\nTo: Bob <bob@example.org>, carol@example.org\r\n",
	"From: =?UTF-8?B?w4lsb2RpZQ==?= <e@example.org>\r\nSubject: =?ISO-8859-1?Q?Caf=E9?= time\r\nMessage-ID: <a2@example.org>\r\nCc: =?UTF-8?Q?Zo=C3=AB?= <zoe@example.org>\r\n",
	"From: =?ISO-2022-JP?B?GyRCJUYlOSVIGyhC?= <jp@example.org>\r\nSubject: =?windows-1252?Q?=93quoted=94?=\r\nMessage-ID: <a3@example.org>\r\n",
	"From: =?KOI8-R?B?8NLJ18XU?= <ru@example.org>\r\nSubject: =?GB2312?B?xOO6ww==?= and =?utf-8?q?mixed?=\r\nMessage-ID: <a4@example.org>\r\n",
	"From: Folded\r\n Name <fold@example.org>\r\nSubject: A folded\r\n\tsubject line\r\nMessage-ID:\r\n <a5@example.org>\r\nTo: one@example.org,\r\n two@example.org\r\n",
	"Subject: No sender\r\n",
	"From: First <first@example.org>\r\nFrom: Second <second@example.org>\r\nSubject: One\r\nSubject: Two\r\nMessage-ID: <d1@example.org>\r\nMessage-ID: <d2@example.org>\r\nTo: t1@example.org\r\nTo: t2@example.org\r\n",
	"From: Group: one@example.org, Two <two@example.org>;, solo@example.org\r\nSubject: group\r\nTo: Team: a@example.org, b@example.org;\r\n",
	"From: undisclosed-recipients:;\r\nSubject: empty group\r\nTo: undisclosed-recipients:;\r\n",
	"From: \"Last, First\" <lf@example.org>, Other <OTHER@Example.ORG>\r\nSubject: quoted comma\r\n",
	"From: bare@example.org (Comment Name)\r\nSubject: comment\r\n",
	"From: not an address\r\nSubject: broken from\r\nMessage-ID: not-bracketed@example.org\r\n",
	"From: <@route.example:routed@example.org>\r\nSubject: route\r\n",
	"From: Name <noat>\r\nSubject: no at\r\n",
	"From: =?UTF-8?B?invalid***?= <bad@example.org>\r\nSubject: =?UNKNOWN-CS?Q?x?=\r\n",
	"From: Ünicode Raw <raw@example.org>\r\nSubject: Raw ünïcode\r\n",
	"From: =?UTF-8?Q?a?= =?UTF-8?Q?b?= <adj@example.org>\r\nSubject: =?UTF-8?Q?a?=   =?UTF-8?Q?b?=\r\n",
	"From: a@example.org,, ,b@example.org\r\nSubject:\r\n",
	"From: \"quoted \\\"inner\\\"\" <q@example.org>\r\nSubject: tab\there\r\n",
	"Date: Mon, 2 Nov 2026 10:00:00 +0000\r\nFrom: d@example.org\r\nSubject: dated\r\n",
	"Date: 2 Nov 26 10:00 EST\r\nFrom: d@example.org\r\nSubject: odd date\r\n",
	"Date: garbage\r\nFrom: d@example.org\r\nSubject: bad date\r\n",
	"From: x@example.org\r\nMessage-ID: <a6@example.org> trailing\r\nSubject: id trailing\r\n",
	"From: x@example.org\r\nMessage-ID: <a7@[127.0.0.1]>\r\n",
	"From: Very Long " + strings.Repeat("name ", 40) + "<long@example.org>\r\nSubject: " + strings.Repeat("word ", 100) + "\r\n",
}

// paddingFields makes a header longer than 32 KB, so its fields are read without ENVELOPE.
var paddingFields = strings.Repeat("X-Padding: "+strings.Repeat("p", 990)+"\r\n", 40)

// addressList is a list of n addresses, about 40 bytes each.
func addressList(prefix string, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("%s Person %d <%s.%d@example.org>", prefix, i, strings.ToLower(prefix), i)
	}
	return strings.Join(parts, ", ")
}

// view is what the list and the conversation view show of one message.
type view struct {
	subject, id, date string
	from, to, cc      []pbmail.Person
	participants      []pbmail.Person
}

func (v view) String() string {
	return fmt.Sprintf("subject %q id %q date %q from %v to %v cc %v participants %v", v.subject, v.id, v.date, v.from, v.to, v.cc, v.participants)
}

// fill writes one message per header into a new folder, in order, so the first has UID 1.
func fill(t *testing.T, pool *pbmail.Pool, acct pbmail.Account, folder string, headers []string) {
	t.Helper()
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		if err := c.Client.Create(folder, nil).Wait(); err != nil {
			return err
		}
		for _, h := range headers {
			raw := h + "\r\nBody.\r\n"
			cmd := c.Client.Append(folder, int64(len(raw)), nil)
			if _, err := cmd.Write([]byte(raw)); err != nil {
				return err
			}
			if err := cmd.Close(); err != nil {
				return err
			}
			if _, err := cmd.Wait(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func date(d time.Time) string {
	if d.IsZero() {
		return ""
	}
	return d.UTC().Format(time.RFC3339)
}

// oldViews is what Postbox showed before: everything from dovecot's ENVELOPE.
func oldViews(t *testing.T, pool *pbmail.Pool, acct pbmail.Account, folder string, n int) []view {
	t.Helper()
	people := func(addrs []imap.Address) []pbmail.Person {
		out := []pbmail.Person{}
		for _, a := range addrs {
			if !a.IsGroupStart() && !a.IsGroupEnd() {
				out = append(out, pbmail.Person{Name: a.Name, Email: strings.ToLower(a.Addr())})
			}
		}
		return out
	}
	views := make([]view, n)
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		if _, err := c.Client.Select(folder, nil).Wait(); err != nil {
			return err
		}
		var all imap.UIDSet
		all.AddRange(1, imap.UID(n))
		bufs, err := c.Client.Fetch(all, &imap.FetchOptions{UID: true, Envelope: true, InternalDate: true}).Collect()
		if err != nil {
			return err
		}
		for _, b := range bufs {
			e := b.Envelope
			v := view{subject: e.Subject, id: e.MessageID, date: date(e.Date), from: people(e.From), to: people(e.To), cc: people(e.Cc), participants: []pbmail.Person{}}
			if e.Date.IsZero() { // a missing or unreadable Date shows the arrival
				v.date = date(b.InternalDate)
			}
			seen := map[string]bool{}
			for _, a := range e.From { // the list kept group markers, as empty people
				p := pbmail.Person{Name: a.Name, Email: strings.ToLower(a.Addr())}
				if !seen[p.Email] {
					seen[p.Email] = true
					v.participants = append(v.participants, p)
				}
			}
			views[b.UID-1] = v
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return views
}

// newViews is what Postbox shows now, from the list and the conversation view.
func newViews(t *testing.T, pool *pbmail.Pool, acct pbmail.Account, folder string, n int) []view {
	t.Helper()
	views := make([]view, n)
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) error {
		uids := make([]imap.UID, n)
		for i := range uids {
			uids[i] = imap.UID(i + 1)
		}
		msgs, err := c.Messages(folder, uids)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			views[m.UID-1] = view{subject: m.Subject, id: m.MessageID(), date: date(m.Date), from: m.From, to: m.To, cc: m.Cc}
		}
		page, err := c.Conversations(folder, 0, 0)
		if err != nil {
			return err
		}
		for _, conv := range page.Conversations {
			if len(conv.UIDs) != 1 {
				return fmt.Errorf("conversation of %v: each message should be its own", conv.UIDs)
			}
			v := &views[conv.UIDs[0]-1]
			v.participants = conv.Participants
			if conv.Subject != v.subject {
				return fmt.Errorf("message %d: list subject %q, view subject %q", conv.UIDs[0], conv.Subject, v.subject)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return views
}

func sameView(a, b view) bool {
	return a.subject == b.subject && a.id == b.id && a.date == b.date && slices.Equal(a.from, b.from) &&
		slices.Equal(a.to, b.to) && slices.Equal(a.cc, b.cc) && slices.Equal(a.participants, b.participants)
}

// Over the same varied headers, the list and the conversation view show exactly what ENVELOPE
// gave for a header up to 32 KB. A longer header, read from its fields, shows the same except
// where dovecot's lenient reading of a broken or grouped From cannot be matched.
func TestHeaderParity(t *testing.T) {
	pool, acct := owner(t, "mcpheavy@example.test")
	padded := make([]string, len(parityHeaders))
	for i, h := range parityHeaders {
		padded[i] = paddingFields + h
	}
	fill(t, pool, acct, "Parity", parityHeaders)
	fill(t, pool, acct, "Padded", padded)

	// Where the fields cannot match: dovecot keeps group markers (shown in the list as an empty
	// person), and makes addresses of broken entries; the fields show what parses.
	differs := map[string]bool{"group": true, "empty group": true, "broken from": true, "route": true, "no at": true, "": true}
	for _, folder := range []string{"Parity", "Padded"} {
		old, now := oldViews(t, pool, acct, folder, len(parityHeaders)), newViews(t, pool, acct, folder, len(parityHeaders))
		for i := range parityHeaders {
			if sameView(old[i], now[i]) {
				continue
			}
			if folder == "Padded" && differs[old[i].subject] && old[i].subject == now[i].subject && slices.Equal(old[i].to, now[i].to) {
				t.Logf("%s %d differs as expected:\n old %v\n new %v", folder, i+1, old[i], now[i])
				continue
			}
			t.Errorf("%s %d:\n old %v\n new %v", folder, i+1, old[i], now[i])
		}
	}
}

// A field longer than its cap is cut, keeping what came whole before the cut and ending in the
// cut mark; the fields around it are as ENVELOPE gave them.
func TestHeaderCut(t *testing.T) {
	pool, acct := owner(t, "mcpheavy@example.test")
	long := addressList("Rcpt", 1500) // about 60 KB
	words := strings.Repeat("=?UTF-8?Q?caf=C3=A9?= ", 3000)
	headers := []string{
		"From: Alice <alice@example.org>\r\nSubject: Long To\r\nTo: " + long + "\r\nCc: cc@example.org\r\n",
		"From: " + addressList("Sender", 1500) + "\r\nSubject: Long From\r\n",
		"From: Alice <alice@example.org>\r\nSubject: " + words + "\r\n",
		// Over 1 MB: read from its first 32 KB, so the fields after the long To are not reached.
		"From: Alice <alice@example.org>\r\nSubject: Huge\r\nTo: " + strings.Repeat(long+", ", 20) + "z@example.org\r\nCc: cc@example.org\r\n",
	}
	fill(t, pool, acct, "Cut", headers)
	old, now := oldViews(t, pool, acct, "Cut", len(headers)), newViews(t, pool, acct, "Cut", len(headers))
	prefix := func(cut, whole []pbmail.Person) bool {
		n := len(cut) - 1
		return n > 100 && n < len(whole) && cut[n] == (pbmail.Person{Name: pbmail.CutMark}) && slices.Equal(cut[:n], whole[:n])
	}
	alice := []pbmail.Person{{Name: "Alice", Email: "alice@example.org"}}
	if v := now[0]; v.subject != "Long To" || !slices.Equal(v.from, alice) || !prefix(v.to, old[0].to) || !slices.Equal(v.cc, old[0].cc) {
		t.Errorf("long To: %d of %d, %v %v %v", len(v.to), len(old[0].to), v.subject, v.from, v.cc)
	}
	if v := now[1]; v.subject != "Long From" || !prefix(v.from, old[1].from) || !prefix(v.participants, old[1].participants) {
		t.Errorf("long From: %d of %d, participants %d of %d", len(v.from), len(old[1].from), len(v.participants), len(old[1].participants))
	}
	if v := now[2]; !strings.HasSuffix(v.subject, "café"+pbmail.CutMark) || !strings.HasPrefix(old[2].subject, strings.TrimSuffix(v.subject, pbmail.CutMark)) {
		t.Errorf("long subject: %d of %d bytes, ends %q", len(v.subject), len(old[2].subject), v.subject[max(0, len(v.subject)-20):])
	}
	if v := now[3]; v.subject != "Huge" || !slices.Equal(v.from, alice) || !prefix(v.to, old[3].to) || len(v.cc) != 0 {
		t.Errorf("huge header: %v %v, to %d of %d, cc %v", v.subject, v.from, len(v.to), len(old[3].to), v.cc)
	}
}

// A folder holding a message with enormous header fields still lists, and its other
// conversations are intact. dovecot 2.4.5 aborts on this message's ENVELOPE, which is why it is
// read from the start of its header instead.
func TestHostileHeaderFolder(t *testing.T) {
	pool, acct := owner(t, "mcpheavy@example.test")
	list := strings.Repeat(addressList("Huge", 250)+", ", 1000) + "z@example.org" // about 10 MB
	headers := []string{
		"From: Alice <alice@example.org>\r\nSubject: Before\r\nMessage-ID: <before@example.org>\r\n",
		"Subject: Hostile\r\nFrom: " + list + "\r\nTo: " + list + "\r\nCc: " + list + "\r\nReply-To: " + list + "\r\n",
		"From: Bob <bob@example.org>\r\nSubject: After\r\nMessage-ID: <after@example.org>\r\n",
		"From: Carol <carol@example.org>\r\nSubject: Re: Before\r\nIn-Reply-To: <before@example.org>\r\nReferences: <before@example.org>\r\n",
	}
	fill(t, pool, acct, "Heavy", headers)
	var page *pbmail.Page
	var hostile []pbmail.Message
	err := pool.Do(t.Context(), acct, func(c *pbmail.Conn) (err error) {
		if page, err = c.Conversations("Heavy", 0, 0); err != nil {
			return err
		}
		hostile, _, err = c.Conversation("Heavy", 2, "", 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]pbmail.Person{
		"Before": {{Name: "Alice", Email: "alice@example.org"}, {Name: "Carol", Email: "carol@example.org"}},
		"After":  {{Name: "Bob", Email: "bob@example.org"}},
	}
	got := map[string]pbmail.Conversation{}
	for _, c := range page.Conversations {
		got[c.Subject] = c
	}
	if len(page.Conversations) != 3 {
		t.Errorf("%d conversations, want 3", len(page.Conversations))
	}
	for subject, people := range want {
		if c := got[subject]; !slices.Equal(c.Participants, people) || c.Snippet != "Body." {
			t.Errorf("%q: %+v", subject, c)
		}
	}
	h := got["Hostile"]
	if n := len(h.Participants); n < 100 || h.Participants[n-1] != (pbmail.Person{Name: pbmail.CutMark}) {
		t.Errorf("hostile participants: %d", n)
	}
	if len(hostile) != 1 || len(hostile[0].From) < 100 || hostile[0].From[len(hostile[0].From)-1].Name != pbmail.CutMark {
		t.Errorf("hostile conversation: %d messages", len(hostile))
	}
}
