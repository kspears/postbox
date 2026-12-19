package mail

import (
	"cmp"
	"context"
	"fmt"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// fakeMsg is one message of headerServer: its envelope fields as the message has them, and the
// ENVELOPE the server gives for them.
type fakeMsg struct {
	header   string
	envelope string
	size     int  // RFC822.SIZE; 0 for the header and a short body
	broken   bool // the server refuses any FETCH of its BODYSTRUCTURE
	gone     bool // expunged after its flags were read: no FETCH without FLAGS gives it
	// structure is the BODYSTRUCTURE the server gives; empty for a short text/plain body.
	structure string
}

// person is a test address as an ENVELOPE address and as a header address.
type person struct{ name, box string }

func (p person) env() string    { return fmt.Sprintf(`(%q NIL %q "example.test")`, p.name, p.box) }
func (p person) header() string { return fmt.Sprintf("%s <%s@example.test>", p.name, p.box) }

func envList(ps []person) string {
	if len(ps) == 0 {
		return "NIL"
	}
	var b strings.Builder
	b.WriteString("(")
	for _, p := range ps {
		b.WriteString(p.env())
	}
	return b.String() + ")"
}

func headerList(ps []person) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.header()
	}
	return strings.Join(parts, ", ")
}

// plainMsg is a message whose fields fit in ENVELOPE.
func plainMsg(subject, id string, from, to []person) fakeMsg {
	h := "From: " + headerList(from) + "\r\nSubject: " + subject + "\r\nMessage-ID: <" + id + ">\r\n"
	if len(to) > 0 {
		h += "To: " + headerList(to) + "\r\n"
	}
	return fakeMsg{
		header: h,
		envelope: fmt.Sprintf(`("Wed, 16 Dec 2026 10:00:00 +0000" %q %s %s %s %s NIL NIL NIL "<%s>")`,
			subject, envList(from), envList(from), envList(from), envList(to), id),
	}
}

func persons(prefix string, n int) []person {
	ps := make([]person, n)
	for i := range ps {
		ps[i] = person{fmt.Sprintf("%s %d", prefix, i), fmt.Sprintf("%s.%d", strings.ToLower(prefix), i)}
	}
	return ps
}

var (
	reSection = regexp.MustCompile(`BODY\.PEEK\[([^\]]*)\](?:<(\d+)\.(\d+)>)?`)
	reFields  = regexp.MustCompile(`HEADER\.FIELDS \(([^)]*)\)`)
	reField   = regexp.MustCompile(`(?m)^[^ \t\r\n][^\n]*\n(?:[ \t][^\n]*\n)*`)
)

// headerServer serves msgs in INBOX and records each UID FETCH, with the UIDs it asked for.
// Given a Sent folder it serves that too; without one, any folder is INBOX. Like dovecot, it
// drops the connection on a command line past 64 KiB.
type headerServer struct {
	pool     *Pool
	mu       sync.Mutex
	log      []fetchLog
	searches []int    // the length of each UID SEARCH line
	opened   []string // each SELECT or EXAMINE and the folder it names
}

// maxCommandLine is dovecot's limit on a command line (imap_max_line_length, 64 KiB).
const maxCommandLine = 64 << 10

type fetchLog struct {
	items string
	uids  []imap.UID
}

func newHeaderServer(t *testing.T, msgs map[imap.UID]fakeMsg) *headerServer {
	t.Helper()
	return newMailServer(t, msgs, nil)
}

func newMailServer(t *testing.T, inbox, sent map[imap.UID]fakeMsg) *headerServer {
	t.Helper()
	s := &headerServer{}
	selected := inbox // the folder last selected, on any connection: tests use one at a time
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		s.mu.Lock()
		msgs := selected
		s.mu.Unlock()
		if len(line) > maxCommandLine {
			return "* BYE Too long argument.\r\n", true
		}
		switch {
		case verb == "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		case verb == "SELECT" || verb == "EXAMINE":
			msgs = inbox
			if name := strings.Trim(strings.SplitN(line, " ", 3)[2], `"`); sent != nil && name != "INBOX" {
				if name != "Sent" {
					return tag + " NO [NONEXISTENT] no such mailbox\r\n", false
				}
				msgs = sent
			}
			s.mu.Lock()
			selected = msgs
			s.opened = append(s.opened, verb+" "+strings.Trim(strings.SplitN(line, " ", 3)[2], `"`))
			s.mu.Unlock()
			return fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n", len(msgs)) + tag + " OK [READ-WRITE] done\r\n", false
		case verb == "UID" && strings.Contains(line, " SEARCH "):
			s.mu.Lock()
			s.searches = append(s.searches, len(line))
			s.mu.Unlock()
			return "* SEARCH" + search(line, msgs) + "\r\n" + tag + " OK\r\n", false
		case verb == "UID" && strings.Contains(line, " THREAD "):
			// One thread of every message, oldest first.
			var uids []string
			for u := range msgs {
				uids = append(uids, strconv.Itoa(int(u)))
			}
			slices.SortFunc(uids, func(a, b string) int { x, _ := strconv.Atoi(a); y, _ := strconv.Atoi(b); return x - y })
			return "* THREAD (" + strings.Join(uids, " ") + ")\r\n" + tag + " OK\r\n", false
		case verb == "UID" && strings.Contains(line, " SORT "):
			var uids []string
			for u := range msgs {
				uids = append(uids, strconv.Itoa(int(u)))
			}
			return "* SORT " + strings.Join(uids, " ") + "\r\n" + tag + " OK\r\n", false
		case verb == "UID" && strings.Contains(line, " FETCH "):
			out, ok := s.fetch(line, msgs)
			if !ok {
				return tag + " NO [SERVERBUG] cannot read the message\r\n", false
			}
			return out + tag + " OK done\r\n", false
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	s.pool = NewPool(t.Context(), testServer(addr), clk.Now)
	return s
}

// search answers a search of In-Reply-To and References for quoted Message-IDs as dovecot's
// full-text search (flatcurve, substring matching, the address tokenizer) does: the id is split
// into words, and a message matches when its fields hold any word of any id. So it finds every
// true answer and many messages that answer something else. The UIDs come each led by a space.
func search(line string, msgs map[imap.UID]fakeMsg) string {
	var words []string
	for _, id := range regexp.MustCompile(`"(<[^"]*>)"`).FindAllStringSubmatch(line, -1) {
		words = append(words, reSearchWord.FindAllString(id[1], -1)...)
	}
	var out strings.Builder
	for u, m := range msgs {
		fields := strings.ToLower(pick(m.header, []string{"In-Reply-To", "References"}))
		if slices.ContainsFunc(words, func(w string) bool { return strings.Contains(fields, strings.ToLower(w)) }) {
			fmt.Fprintf(&out, " %d", u)
		}
	}
	return out.String()
}

var reSearchWord = regexp.MustCompile(`[\p{L}\p{N}]+`)

func parseUIDs(set string) []imap.UID {
	var out []imap.UID
	for _, r := range strings.Split(set, ",") {
		lo, hi, ok := strings.Cut(r, ":")
		a, _ := strconv.Atoi(lo)
		b := a
		if ok {
			b, _ = strconv.Atoi(hi)
		}
		for u := min(a, b); u <= max(a, b); u++ {
			out = append(out, imap.UID(u))
		}
	}
	return out
}

// pick returns the fields of header named in names, in the order the header has them.
func pick(header string, names []string) string {
	var b strings.Builder
	for _, f := range reField.FindAllString(header, -1) {
		name, _, _ := strings.Cut(f, ":")
		name = strings.TrimRight(name, " \t") // as dovecot picks "Name\t:" for Name
		if slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) }) {
			b.WriteString(f)
		}
	}
	return b.String() + "\r\n"
}

func (s *headerServer) fetch(line string, msgs map[imap.UID]fakeMsg) (string, bool) {
	words := strings.SplitN(line, " ", 5)
	uids, items := parseUIDs(words[3]), words[4]
	s.mu.Lock()
	s.log = append(s.log, fetchLog{items, uids})
	s.mu.Unlock()
	var b strings.Builder
	for _, uid := range uids {
		if msgs[uid].broken && strings.Contains(items, "BODYSTRUCTURE") {
			return "", false
		}
	}
	for i, uid := range uids {
		m, ok := msgs[uid]
		if !ok || m.gone && !strings.Contains(items, "FLAGS") {
			continue
		}
		fmt.Fprintf(&b, "* %d FETCH (UID %d", i+1, uid)
		if strings.Contains(items, "FLAGS") {
			b.WriteString(` FLAGS (\Seen)`)
		}
		if strings.Contains(items, "RFC822.SIZE") {
			fmt.Fprintf(&b, " RFC822.SIZE %d", cmp.Or(m.size, len(m.header)+8))
		}
		if strings.Contains(items, "INTERNALDATE") {
			fmt.Fprintf(&b, ` INTERNALDATE "16-Dec-2026 %02d:%02d:00 +0000"`, 10+uid/60%14, uid%60)
		}
		if strings.Contains(items, "ENVELOPE") {
			b.WriteString(" ENVELOPE " + m.envelope)
		}
		if strings.Contains(items, "BODYSTRUCTURE") {
			b.WriteString(" BODYSTRUCTURE " + cmp.Or(m.structure, `("text" "plain" ("charset" "utf-8") NIL NIL "7bit" 2 1 NIL NIL NIL NIL)`))
		}
		for _, sec := range reSection.FindAllStringSubmatch(items, -1) {
			data := "Hi"
			if f := reFields.FindStringSubmatch(sec[1]); f != nil {
				data = pick(m.header, strings.Fields(strings.ReplaceAll(f[1], `"`, "")))
			} else if sec[1] == "HEADER" {
				data = m.header + "\r\n"
			}
			origin := ""
			if sec[2] != "" {
				off, _ := strconv.Atoi(sec[2])
				n, _ := strconv.Atoi(sec[3])
				data = data[min(off, len(data)):min(off+n, len(data))]
				origin = "<" + sec[2] + ">"
			}
			fmt.Fprintf(&b, " BODY[%s]%s {%d}\r\n%s", sec[1], origin, len(data), data)
		}
		b.WriteString(")\r\n")
	}
	return b.String(), true
}

// idProbeItem is how the stamp's probe of the Message-ID and In-Reply-To fields reads in a FETCH.
var idProbeItem = fmt.Sprintf(`BODY.PEEK[HEADER.FIELDS ("Message-ID" "In-Reply-To")]<%d.1>`, maxIDFields)

// asked returns the UIDs each FETCH whose items contain item asked for, and the largest
// number in one FETCH. The stamp's probe of the Message-ID and In-Reply-To fields' length does
// not count as asking for header fields.
func (s *headerServer) asked(item string) (uids map[imap.UID]bool, largest int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	uids = map[imap.UID]bool{}
	for _, l := range s.log {
		if strings.Contains(strings.Replace(l.items, idProbeItem, "", 1), item) {
			for _, u := range l.uids {
				uids[u] = true
			}
			largest = max(largest, len(l.uids))
		}
	}
	return uids, largest
}

func (s *headerServer) summarise(t *testing.T, threads [][]imap.UID) []Conversation {
	t.Helper()
	var convs []Conversation
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		if _, err := c.Client.Select("INBOX", nil).Wait(); err != nil {
			return err
		}
		convs, err = c.summarise(threads)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return convs
}

// hostileMsg has From and To lists of size bytes each, far past what ENVELOPE may read.
func hostileMsg(size int) fakeMsg {
	from := persons("Sender", size/30)
	to := persons("Rcpt", size/30)
	return fakeMsg{
		header: "From: " + headerList(from) + "\r\nTo: " + headerList(to) + "\r\nCc: " + headerList(to) +
			"\r\nSubject: Hostile\r\nMessage-ID: <hostile@example.test>\r\n",
		envelope: `(NIL "never asked for" NIL NIL NIL NIL NIL NIL NIL NIL)`,
	}
}

// Messages with enormous header fields cannot stop a folder listing. One whose header is under
// maxFilteredHeader is read from its fields, each cut at maxEnvelopeBytes by the server; a
// longer one, whose fields could make the server abort, from its first maxEnvelopeBytes. The
// other conversations are untouched.
func TestListHostileHeader(t *testing.T) {
	alice, bob := []person{{"Alice", "alice"}}, []person{{"Bob", "bob"}}
	msgs := map[imap.UID]fakeMsg{
		1: plainMsg("Lunch", "1@example.test", alice, bob),
		2: plainMsg("Re: Lunch", "2@example.test", bob, alice),
		3: hostileMsg(200 << 10),
		4: plainMsg("Notes", "4@example.test", alice, nil),
		5: hostileMsg(2 << 20),
	}
	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{{4}, {3}, {5}, {1, 2}})
	if asked, _ := s.asked("ENVELOPE"); asked[3] || asked[5] {
		t.Errorf("asked for ENVELOPE of %v", asked)
	}
	// The Message-ID and In-Reply-To are asked of a short header alone: dovecot aborts when
	// the fields it picks out of a header pass about 10 MB.
	s.mu.Lock()
	for _, l := range s.log {
		if strings.Contains(l.items, idProbeItem) && (slices.Contains(l.uids, 3) || slices.Contains(l.uids, 5)) {
			t.Errorf("asked for the Message-ID and In-Reply-To of a long header: %v", l.uids)
		}
	}
	s.mu.Unlock()
	if asked, _ := s.asked("HEADER.FIELDS"); asked[5] {
		t.Error("asked for the fields of a header over maxFilteredHeader")
	}
	if len(convs) != 4 {
		t.Fatalf("%d conversations, want 4", len(convs))
	}
	want := []struct {
		subject string
		people  []Person
		ids     []string
	}{
		{"Notes", []Person{{"Alice", "alice@example.test"}}, []string{"4@example.test"}},
		{"Hostile", nil, []string{"hostile@example.test"}},
		{"", nil, nil}, // the subject and Message-ID come after the cut
		{"Lunch", []Person{{"Alice", "alice@example.test"}, {"Bob", "bob@example.test"}}, []string{"1@example.test", "2@example.test"}},
	}
	for i, w := range want {
		c := convs[i]
		if c.Subject != w.subject || !slices.Equal(c.MessageIDs, w.ids) || w.people != nil && !slices.Equal(c.Participants, w.people) {
			t.Errorf("conversation %d: %q %v %v, want %q %v %v", i, c.Subject, c.MessageIDs, c.Participants, w.subject, w.ids, w.people)
		}
	}
	for _, i := range []int{1, 2} {
		ps := convs[i].Participants
		if n := len(ps); n < 100 || n > maxEnvelopeBytes/20 || ps[0] != (Person{"Sender 0", "sender.0@example.test"}) || ps[n-1] != (Person{Name: CutMark}) {
			t.Errorf("conversation %d participants: %d, ends %v", i, n, ps[max(n-2, 0):])
		}
	}
}

// A conversation view cuts To and Cc as the list cuts From, and keeps the rest of the message.
func TestMessagesHostileHeader(t *testing.T) {
	h := hostileMsg(200 << 10)
	h.header = strings.Replace(h.header, h.header[:strings.Index(h.header, "\r\nTo:")], "From: Mallory <mallory@example.test>", 1)
	s := newHeaderServer(t, map[imap.UID]fakeMsg{3: h, 4: plainMsg("Notes", "4@example.test", []person{{"Alice", "alice"}}, []person{{"Bob", "bob"}})})
	var msgs []Message
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		msgs, err = c.Messages("INBOX", []imap.UID{3, 4})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if asked, _ := s.asked("ENVELOPE"); asked[3] || !asked[4] {
		t.Errorf("ENVELOPE asked for %v, want 4 alone", asked)
	}
	if len(msgs) != 2 {
		t.Fatalf("%d messages, want 2", len(msgs))
	}
	m := msgs[0]
	if m.Subject != "Hostile" || m.MessageID() != "hostile@example.test" || !slices.Equal(m.From, []Person{{"Mallory", "mallory@example.test"}}) {
		t.Errorf("hostile message: %q %q %v", m.Subject, m.MessageID(), m.From)
	}
	for name, list := range map[string][]Person{"to": m.To, "cc": m.Cc} {
		if n := len(list); n < 100 || n > maxEnvelopeBytes/20 || list[0] != (Person{"Rcpt 0", "rcpt.0@example.test"}) || list[n-1] != (Person{Name: CutMark}) {
			t.Errorf("%s: %d, ends %v", name, n, list[max(n-2, 0):])
		}
	}
	if o := msgs[1]; o.Subject != "Notes" || !slices.Equal(o.To, []Person{{"Bob", "bob@example.test"}}) || len(o.Cc) != 0 {
		t.Errorf("other message: %+v", o)
	}
}

// ENVELOPE is read in batches, so a long conversation does not hold every message's at once.
func TestHeadlineBatches(t *testing.T) {
	defer func(n int) { listNewest = n }(listNewest)
	listNewest = 1 << 30 // every message read, to test the batches
	msgs := map[imap.UID]fakeMsg{}
	var thread []imap.UID
	for u := imap.UID(1); u <= 100; u++ {
		msgs[u] = plainMsg("Hi", fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
		thread = append(thread, u)
	}
	// Twenty more whose headers are between 8 and 16 KB long: 180 KB together.
	for u := imap.UID(101); u <= 120; u++ {
		msgs[u] = plainMsg("Big", fmt.Sprintf("%d@example.test", u), persons("Sender", 300), nil)
		thread = append(thread, u)
	}
	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{thread})
	if len(convs) != 1 || convs[0].Count != 120 || len(convs[0].Participants) != 301 {
		t.Fatalf("got %d conversations, %+v", len(convs), convs)
	}
	asked, largest := s.asked("ENVELOPE")
	if len(asked) != 120 || largest > maxBatch {
		t.Errorf("ENVELOPE for %d messages, at most %d at once; want 120, at most %d", len(asked), largest, maxBatch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.log {
		size := 0
		for _, u := range l.uids {
			size += len(msgs[u].header)
		}
		if strings.Contains(l.items, "ENVELOPE") && size > envelopeBudget {
			t.Errorf("one FETCH asked for the ENVELOPE of %d bytes of header", size)
		}
	}
}

// The participants list takes time in proportion to the senders, not their square.
func TestParticipantsLinear(t *testing.T) {
	defer func(n int) { listNewest = n }(listNewest)
	listNewest = 1 << 30 // every message read, to time the participants of all
	run := func(n int) time.Duration {
		msgs := map[imap.UID]fakeMsg{}
		var thread []imap.UID
		for u := 1; u <= n; u++ {
			msgs[imap.UID(u)] = plainMsg("Hi", fmt.Sprintf("%d@example.test", u), persons(fmt.Sprintf("S%d", u), 200), nil)
			thread = append(thread, imap.UID(u))
		}
		s := newHeaderServer(t, msgs)
		best := time.Hour
		for range 3 {
			start := time.Now()
			convs := s.summarise(t, [][]imap.UID{thread})
			best = min(best, time.Since(start))
			if got := len(convs[0].Participants); got != 200*n {
				t.Fatalf("%d participants, want %d", got, 200*n)
			}
		}
		return best
	}
	small, large := run(40), run(160)
	// Four times the senders: about four times the time when linear, sixteen when quadratic.
	if large > 8*small {
		t.Errorf("40 messages took %v, 160 took %v", small, large)
	}
}

// envelopeFixtures are header fields and the ENVELOPE dovecot 2.4.5 gave for them, as the IMAP
// library decodes it: subject, Message-ID, date (RFC 3339, "" for none) and From.
var envelopeFixtures = []struct {
	raw, subject, id, date string
	from                   []imap.Address
}{
	{"From: Alice <alice@example.org>\r\nSubject: Plain\r\nMessage-ID: <a1@example.org>\r\n\r\n", "Plain", "a1@example.org", "", []imap.Address{{Name: "Alice", Mailbox: "alice", Host: "example.org"}}},
	{"From: =?UTF-8?B?w4lsb2RpZQ==?= <e@example.org>\r\nSubject: =?ISO-8859-1?Q?Caf=E9?= time\r\nMessage-ID: <a2@example.org>\r\n\r\n", "Café time", "a2@example.org", "", []imap.Address{{Name: "Élodie", Mailbox: "e", Host: "example.org"}}},
	{"From: =?ISO-2022-JP?B?GyRCJUYlOSVIGyhC?= <jp@example.org>\r\nSubject: =?windows-1252?Q?=93quoted=94?=\r\nMessage-ID: <a3@example.org>\r\n\r\n", "“quoted”", "a3@example.org", "", []imap.Address{{Name: "テスト", Mailbox: "jp", Host: "example.org"}}},
	{"From: =?KOI8-R?B?8NLJ18XU?= <ru@example.org>\r\nSubject: =?GB2312?B?xOO6ww==?= and =?utf-8?q?mixed?=\r\nMessage-ID: <a4@example.org>\r\n\r\n", "你好 and mixed", "a4@example.org", "", []imap.Address{{Name: "Привет", Mailbox: "ru", Host: "example.org"}}},
	{"From: Folded\r\n Name <fold@example.org>\r\nSubject: A folded\r\n\tsubject line\r\nMessage-ID:\r\n <a5@example.org>\r\n\r\n", "A folded subject line", "a5@example.org", "", []imap.Address{{Name: "Folded Name", Mailbox: "fold", Host: "example.org"}}},
	{"Subject: No sender\r\n\r\n", "No sender", "", "", []imap.Address(nil)},
	{"From: First <first@example.org>\r\nFrom: Second <second@example.org>\r\nSubject: One\r\nSubject: Two\r\nMessage-ID: <d1@example.org>\r\nMessage-ID: <d2@example.org>\r\n\r\n", "Two", "d2@example.org", "", []imap.Address{{Name: "First", Mailbox: "first", Host: "example.org"}, {Name: "Second", Mailbox: "second", Host: "example.org"}}},
	{"From: Group: one@example.org, Two <two@example.org>;, solo@example.org\r\nSubject: group\r\n\r\n", "group", "", "", []imap.Address{{Name: "", Mailbox: "Group", Host: ""}, {Name: "", Mailbox: "one", Host: "example.org"}, {Name: "Two", Mailbox: "two", Host: "example.org"}, {Name: "", Mailbox: "", Host: ""}, {Name: "", Mailbox: "solo", Host: "example.org"}}},
	{"From: undisclosed-recipients:;\r\nSubject: empty group\r\n\r\n", "empty group", "", "", []imap.Address{{Name: "", Mailbox: "undisclosed-recipients", Host: ""}, {Name: "", Mailbox: "", Host: ""}}},
	{"From: \"Last, First\" <lf@example.org>, Other <OTHER@Example.ORG>\r\nSubject: quoted comma\r\n\r\n", "quoted comma", "", "", []imap.Address{{Name: "Last, First", Mailbox: "lf", Host: "example.org"}, {Name: "Other", Mailbox: "OTHER", Host: "example.org"}}},
	{"From: bare@example.org (Comment Name)\r\nSubject: comment\r\n\r\n", "comment", "", "", []imap.Address{{Name: "Comment Name", Mailbox: "bare", Host: "example.org"}}},
	{"From: not an address\r\nSubject: broken from\r\nMessage-ID: not-bracketed@example.org\r\n\r\n", "broken from", "", "", []imap.Address{{Name: "not an address", Mailbox: "MISSING_MAILBOX", Host: "MISSING_DOMAIN"}}},
	{"From: <@route.example:routed@example.org>\r\nSubject: route\r\n\r\n", "route", "", "", []imap.Address{{Name: "", Mailbox: "routed", Host: "example.org"}}},
	{"From: Name <noat>\r\nSubject: no at\r\n\r\n", "no at", "", "", []imap.Address{{Name: "Name", Mailbox: "noat", Host: "MISSING_DOMAIN"}}},
	{"From: =?UTF-8?B?invalid***?= <bad@example.org>\r\nSubject: =?UNKNOWN-CS?Q?x?=\r\n\r\n", "=?UNKNOWN-CS?Q?x?=", "", "", []imap.Address{{Name: "=?UTF-8?B?invalid***?=", Mailbox: "bad", Host: "example.org"}}},
	{"From: Ünicode Raw <raw@example.org>\r\nSubject: Raw ünïcode\r\n\r\n", "Raw ünïcode", "", "", []imap.Address{{Name: "Ünicode Raw", Mailbox: "raw", Host: "example.org"}}},
	{"From: =?UTF-8?Q?a?= =?UTF-8?Q?b?= <adj@example.org>\r\nSubject: =?UTF-8?Q?a?=   =?UTF-8?Q?b?=\r\n\r\n", "ab", "", "", []imap.Address{{Name: "ab", Mailbox: "adj", Host: "example.org"}}},
	{"From: a@example.org,, ,b@example.org\r\nSubject:\r\n\r\n", "", "", "", []imap.Address{{Name: "", Mailbox: "a", Host: "example.org"}, {Name: "", Mailbox: "MISSING_MAILBOX", Host: "MISSING_DOMAIN"}, {Name: "", Mailbox: "MISSING_MAILBOX", Host: "MISSING_DOMAIN"}, {Name: "", Mailbox: "b", Host: "example.org"}}},
	{"From: \"quoted \\\"inner\\\"\" <q@example.org>\r\nSubject: tab\there\r\n\r\n", "tab here", "", "", []imap.Address{{Name: "quoted \"inner\"", Mailbox: "q", Host: "example.org"}}},
	{"Date: Mon, 2 Nov 2026 10:00:00 +0000\r\nFrom: d@example.org\r\nSubject: dated\r\n\r\n", "dated", "", "2026-11-02T10:00:00Z", []imap.Address{{Name: "", Mailbox: "d", Host: "example.org"}}},
	{"Date: 2 Nov 26 10:00 EST\r\nFrom: d@example.org\r\nSubject: odd date\r\n\r\n", "odd date", "", "2026-11-02T10:00:00Z", []imap.Address{{Name: "", Mailbox: "d", Host: "example.org"}}},
	{"Date: garbage\r\nFrom: d@example.org\r\nSubject: bad date\r\n\r\n", "bad date", "", "", []imap.Address{{Name: "", Mailbox: "d", Host: "example.org"}}},
	{"From: x@example.org\r\nMessage-ID: <a6@example.org> trailing\r\nSubject: id trailing\r\n\r\n", "id trailing", "a6@example.org", "", []imap.Address{{Name: "", Mailbox: "x", Host: "example.org"}}},
	{"From: x@example.org\r\nMessage-ID: <a7@[127.0.0.1]>\r\n\r\n", "", "a7@[127.0.0.1]", "", []imap.Address{{Name: "", Mailbox: "x", Host: "example.org"}}},
	{"From: Very Long name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name <long@example.org>\r\nSubject: word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word \r\n\r\n", "word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word word", "", "", []imap.Address{{Name: "Very Long name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name name", Mailbox: "long", Host: "example.org"}}},
}

// A message too long for ENVELOPE is read from its fields with the same decoding, so it shows
// what ENVELOPE would have, except where the server's lenient reading of a broken or grouped
// address list cannot be matched: those cases are listed, with what is shown instead.
func TestFallbackParity(t *testing.T) {
	differs := map[int][]imap.Address{
		7:  {{Mailbox: "one", Host: "example.org"}, {Name: "Two", Mailbox: "two", Host: "example.org"}, {Mailbox: "solo", Host: "example.org"}}, // no group markers
		8:  nil,                                                                                                                                 // an empty group: no markers
		11: nil,                                                                                                                                 // no address: dovecot makes one of MISSING_MAILBOX@MISSING_DOMAIN
		12: nil,                                                                                                                                 // a source route
		13: nil,                                                                                                                                 // no domain: dovecot gives MISSING_DOMAIN
		17: {{Mailbox: "a", Host: "example.org"}, {Mailbox: "b", Host: "example.org"}},                                                          // empty entries: dovecot makes MISSING_MAILBOX@MISSING_DOMAIN
	}
	for i, f := range envelopeFixtures {
		subject, subjCut, id, date := shortHeadline([]byte(pick(f.raw, shortFields)))
		from, cut := addressField([]byte(pick(f.raw, fromField)), "From")
		want, ok := differs[i]
		if !ok {
			want = f.from
		}
		got := ""
		if !date.IsZero() {
			got = date.Format(time.RFC3339)
		}
		if subject != f.subject || subjCut || id != f.id || got != f.date || cut || !slices.Equal(from, want) {
			t.Errorf("%d %q:\n got %q %q %q %#v %v\nwant %q %q %q %#v", i, f.raw, subject, id, got, from, cut, f.subject, f.id, f.date, want)
		}
	}
}

// A field the server cut keeps what came whole before the cut: a subject its whole words, a list
// its whole addresses, each marked as cut; a cut Message-ID is left out.
func TestFallbackCut(t *testing.T) {
	cut := func(s string) []byte { return []byte(s[:maxEnvelopeBytes]) }
	subject, subjCut, id, _ := shortHeadline(cut("Message-ID: <a@example.test>\r\nSubject: " + strings.Repeat("=?UTF-8?Q?caf=C3=A9?= ", 5000)))
	if id != "a@example.test" || !subjCut || !strings.HasSuffix(subject, "café"+CutMark) || strings.Contains(subject, "=?") {
		t.Errorf("cut subject: %q…%q, id %q", subject[:20], subject[len(subject)-20:], id)
	}
	if _, _, id, _ := shortHeadline(cut("Subject: Hi\r\nMessage-ID: <" + strings.Repeat("a", maxEnvelopeBytes) + ">")); id != "" {
		t.Errorf("cut Message-ID: %.20q", id)
	}
	// The last of a field given more than once counts, so an earlier one does not stand in for
	// a last one that was cut.
	_, _, id, _ = shortHeadline(cut("Message-ID: <early@example.test>\r\nDate: Mon, 14 Dec 2026 10:00:00 +0000\r\nSubject: Hi\r\nMessage-ID: <" + strings.Repeat("a", maxEnvelopeBytes) + ">"))
	if id != "" {
		t.Errorf("an earlier Message-ID stood in for a cut last one: %q", id)
	}
	_, _, _, date := shortHeadline(cut("Date: Mon, 14 Dec 2026 10:00:00 +0000\r\nSubject: Hi\r\nDate: " + strings.Repeat("x", maxEnvelopeBytes)))
	if !date.IsZero() {
		t.Errorf("an earlier Date stood in for a cut last one: %v", date)
	}
	folded := "Subject:" + strings.Repeat("\r\n ", 10912) + " 482913 is your verification code\r\n"
	if subject, subjCut, _, _ := shortHeadline(cut(folded)); !subjCut || subject != "482913 is your"+CutMark {
		t.Errorf("folded subject: %q, cut %v", subject, subjCut)
	}
	if subject, subjCut, _, _ := shortHeadline([]byte("Subject: Hi " + CutMark + "\r\n")); subjCut || subject != "Hi "+CutMark {
		t.Errorf("a subject written with the cut mark: %q, cut %v", subject, subjCut)
	}
	var list strings.Builder
	for i := 0; list.Len() < 2*maxEnvelopeBytes; i++ {
		fmt.Fprintf(&list, `"Last, First %d" <lf%d@example.org>, `, i, i)
	}
	from, wasCut := addressField(cut("From: "+list.String()), "From")
	if !wasCut || len(from) < 500 {
		t.Fatalf("cut list: %d addresses, cut %v", len(from), wasCut)
	}
	for i, a := range from {
		if a.Name != fmt.Sprintf("Last, First %d", i) || a.Addr() != fmt.Sprintf("lf%d@example.org", i) {
			t.Fatalf("address %d: %+v", i, a)
		}
	}
}

// Headers never asks the server to pick fields out of a header over maxFilteredHeader, and keeps
// only the fields the cut at maxEnvelopeBytes left whole.
func TestHeadersLongHeader(t *testing.T) {
	unsub := "List-Unsubscribe: <https://example.test/u>\r\n"
	dkim := strings.Repeat("DKIM-Signature: v=1; "+strings.Repeat("b", 500)+"\r\n", 100)
	s := newHeaderServer(t, map[imap.UID]fakeMsg{
		1: {header: "From: a@example.test\r\n" + unsub},
		2: {header: hostileMsg(2<<20).header + unsub},
		3: {header: "From: a@example.test\r\n" + unsub + dkim},
	})
	var got map[imap.UID]textproto.MIMEHeader
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Headers("INBOX", []imap.UID{1, 2, 3}, "List-Unsubscribe", "DKIM-Signature")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if asked, _ := s.asked("HEADER.FIELDS"); asked[2] {
		t.Error("asked for the fields of a header over maxFilteredHeader")
	}
	if _, ok := got[2]; ok || got[1].Get("List-Unsubscribe") != "<https://example.test/u>" {
		t.Errorf("got %v", got)
	}
	// Fields the cut reached are not read at all: a second List-Unsubscribe or signature could
	// lie past it.
	if _, ok := got[3]; ok {
		t.Errorf("fields past %d bytes were read in part: %v", maxEnvelopeBytes, got[3])
	}
}

// A message whose selected fields pass maxEnvelopeBytes gives none of them, so its unsubscribe
// is never judged on what came before the cut: a second List-Unsubscribe, or a second
// signature, past it.
func TestHeadersCutFields(t *testing.T) {
	pad := strings.Repeat("DKIM-Signature: v=1; d=a.example.test; h=list-unsubscribe; "+strings.Repeat("b", 400)+"\r\n", 90)
	unsub := "List-Unsubscribe: <https://a.example.test/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	s := newHeaderServer(t, map[imap.UID]fakeMsg{
		1: {header: "From: a@a.example.test\r\n" + unsub + pad + "List-Unsubscribe: <https://b.example.test/u>\r\n"},
		2: {header: "From: a@a.example.test\r\n" + unsub + pad + "DKIM-Signature: v=1; d=b.example.test; h=from\r\n"},
		3: {header: "From: a@a.example.test\r\n" + unsub + "DKIM-Signature: v=1; d=a.example.test; h=list-unsubscribe\r\n"},
	})
	var got map[imap.UID]textproto.MIMEHeader
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Headers("INBOX", []imap.UID{1, 2, 3}, "List-Unsubscribe", "List-Unsubscribe-Post", "DKIM-Signature")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_, one := got[1]
	_, two := got[2]
	if one || two || got[3].Get("List-Unsubscribe") == "" {
		t.Errorf("cut fields given: %v %v; whole fields: %v", one, two, got[3])
	}
}

// BodySource reports a header too long to read whole instead of returning part of it.
func TestBodySourceLongHeader(t *testing.T) {
	dkim := strings.Repeat("Received: from x; "+strings.Repeat("b", 500)+"\r\n", 100)
	s := newHeaderServer(t, map[imap.UID]fakeMsg{
		1: {header: hostileMsg(2 << 20).header},
		2: {header: hostileMsg(200 << 10).header},
		3: {header: dkim + "From: a@example.test\r\nSubject: Hi\r\n"},
	})
	for uid, cut := range map[imap.UID]bool{1: true, 2: true, 3: false} {
		var src Source
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			src, err = c.BodySource("INBOX", uid, 1000, "From", "To", "Subject")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if src.HeaderCut != cut || cut && src.Header != nil || !cut && !strings.Contains(string(src.Header), "Subject: Hi") || src.Text != "Hi" {
			t.Errorf("message %d: cut %v, header %.40q, text %q", uid, src.HeaderCut, src.Header, src.Text)
		}
	}
	if asked, _ := s.asked("HEADER.FIELDS"); asked[1] {
		t.Error("asked for the fields of a header over maxFilteredHeader")
	}
}

// With a people limit, a message keeps at most that many people of each list and counts the
// rest, or, when its header was cut, marks that there are more; a conversation keeps that many
// participants and marks more. Nothing larger is kept.
func TestPeopleLimit(t *testing.T) {
	many := persons("Rcpt", 100)
	msgs := map[imap.UID]fakeMsg{
		1: plainMsg("Lots", "1@example.test", many[:50], many),
		2: hostileMsg(200 << 10),
		3: plainMsg("Re: Lots", "3@example.test", persons("Other", 30), nil),
	}
	s := newHeaderServer(t, msgs)
	s.pool.PeopleLimit = 20
	var got []Message
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Messages("INBOX", []imap.UID{1, 2})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d messages", len(got))
	}
	m := got[0]
	if len(m.From) != 20 || m.FromLeft != 30 || len(m.To) != 20 || m.ToLeft != 80 || m.To[19] != (Person{"Rcpt 19", "rcpt.19@example.test"}) {
		t.Errorf("message 1: from %d + %d, to %d + %d", len(m.From), m.FromLeft, len(m.To), m.ToLeft)
	}
	for name, list := range map[string][]Person{"from": got[1].From, "to": got[1].To, "cc": got[1].Cc} {
		if len(list) != 21 || list[20] != (Person{Name: CutMark}) {
			t.Errorf("message 2 %s: %d, ends %v", name, len(list), list[max(len(list)-2, 0):])
		}
	}
	convs := s.summarise(t, [][]imap.UID{{1, 3}, {2}})
	for i, c := range convs {
		if n := len(c.Participants); n != 21 || c.Participants[20] != (Person{Name: CutMark}) {
			t.Errorf("conversation %d: %d participants, ends %v", i, n, c.Participants[max(n-2, 0):])
		}
	}
	// Without a limit, as webmail reads, every person is kept.
	s.pool.PeopleLimit = 0
	err = s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Messages("INBOX", []imap.UID{1})
		return err
	})
	if err != nil || len(got[0].To) != 100 || got[0].ToLeft != 0 {
		t.Errorf("no limit: %v, %d people", err, len(got[0].To))
	}
}

// BODYSTRUCTURE carries the envelope of every attached message, which the header gate does not
// see, so a batch is weighed by the messages' sizes too: one FETCH asks for the structure of
// at most envelopeBudget bytes of message, or of one message.
func TestStructureBatches(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var uids []imap.UID
	for u := imap.UID(1); u <= 40; u++ {
		m := plainMsg("Hi", fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
		m.size = int(u) * 10 << 10
		msgs[u] = m
		uids = append(uids, u)
	}
	s := newHeaderServer(t, msgs)
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) error {
		got, err := c.Messages("INBOX", uids)
		if err == nil && len(got) != 40 {
			t.Errorf("%d messages", len(got))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.log {
		size := 0
		for _, u := range l.uids {
			size += min(msgs[u].size, maxStructureCost)
		}
		if strings.Contains(l.items, "BODYSTRUCTURE") && len(l.uids) > 1 && size > envelopeBudget {
			t.Errorf("one FETCH asked for the structure of %d bytes of mail", size)
		}
	}
}

// A message the server cannot give the structure of costs that message alone: it is read
// without it and marked, and the rest of the list or conversation is read as usual.
func TestStructureFailure(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	for u := imap.UID(1); u <= 5; u++ {
		msgs[u] = plainMsg("Hi", fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
	}
	bad := msgs[3]
	bad.broken = true
	msgs[3] = bad
	s := newHeaderServer(t, msgs)
	var got []Message
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Messages("INBOX", []imap.UID{1, 2, 3, 4, 5})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("%d messages", len(got))
	}
	for _, m := range got {
		if m.Unreadable != (m.UID == 3) || m.UID != 3 && (m.Subject != "Hi" || !m.HasBody) {
			t.Errorf("message %d: unreadable %v, subject %q, body %v", m.UID, m.Unreadable, m.Subject, m.HasBody)
		}
	}
	convs := s.summarise(t, [][]imap.UID{{1, 2}, {3}, {4, 5}})
	if len(convs) != 3 || convs[0].Subject != "Hi" || convs[2].Subject != "Hi" {
		t.Errorf("conversations: %+v", convs)
	}
}

// A panic while a header batch is read gives its weight back, and a call waiting for weight
// gives up with its context, so neither leaves later calls waiting for ever.
func TestHeaderReadingReleased(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var uids []imap.UID
	for u := imap.UID(1); u <= 5; u++ {
		msgs[u] = plainMsg("Hi", fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
		uids = append(uids, u)
	}
	s := newHeaderServer(t, msgs)
	s.pool.LimitHeaderReading = true
	for range 4 {
		func() {
			defer func() { recover() }()
			s.pool.Do(context.Background(), acct("pw"), func(c *Conn) error {
				stamps, err := c.stamps(uids, true)
				if err != nil {
					return err
				}
				return c.headlines(uids, stamps, false, func(headline) { panic("each") })
			})
		}()
	}
	if !headerReading.TryAcquire(maxHeaderReading) {
		t.Fatal("a panic kept header reading's weight")
	}
	// All the weight held elsewhere, a read waits only as long as its context.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := s.pool.Do(ctx, acct("pw"), func(c *Conn) error {
		_, err := c.Messages("INBOX", uids)
		return err
	})
	if err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("a waiting read: %v after %v", err, time.Since(start))
	}
	// So does a body's structure, which is read under the same weight.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	err = s.pool.Do(ctx2, acct("pw"), func(c *Conn) error {
		_, err := c.BodySource("INBOX", 1, 1000)
		return err
	})
	headerReading.Release(maxHeaderReading)
	if err == nil {
		t.Error("a body's structure was read past the weight")
	}
}

// A header the parser stops in gives no fields at all: the fields above the line it stopped
// at could be a forged List-Unsubscribe pair and a copied signature, with the sender's own
// below. The first case is the bytes dovecot 2.4.5 gave for such a message.
func TestHeadersMalformed(t *testing.T) {
	forged := "Authentication-Results: mx.example; dkim=pass header.d=news.example\r\n" +
		"DKIM-Signature: v=1; a=rsa-sha256; d=news.example; s=s1; h=from:subject:list-unsubscribe:list-unsubscribe-post; b=abcdefghijkl; bh=x\r\n" +
		"List-Unsubscribe: <https://attacker.example/collect>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	own := "List-Unsubscribe: <https://news.example/u/1>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	bad := map[string]string{
		"tab before the colon": "List-Unsubscribe-Post\t: x\r\n",
		"NUL":                  "List-Unsubscribe-Post: x\x00y\r\n",
		"bare CR":              "List-Unsubscribe-Post: x\ry\r\n",
		"control byte":         "List-Unsubscribe-Post: x\x01y\r\n",
		"DEL":                  "List-Unsubscribe-Post: x\x7fy\r\n",
	}
	msgs := map[imap.UID]fakeMsg{1: {header: "From: a@news.example\r\n" + forged + own}}
	names := map[imap.UID]string{}
	uid := imap.UID(2)
	for name, line := range bad {
		msgs[uid] = fakeMsg{header: "From: a@news.example\r\n" + forged + line + own}
		names[uid] = name
		uid++
	}
	s := newHeaderServer(t, msgs)
	var uids []imap.UID
	for u := range msgs {
		uids = append(uids, u)
	}
	var got map[imap.UID]textproto.MIMEHeader
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Headers("INBOX", uids, "Authentication-Results", "DKIM-Signature", "List-Unsubscribe", "List-Unsubscribe-Post")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[1].Values("List-Unsubscribe")) != 2 {
		t.Errorf("a well-formed header: %v", got[1])
	}
	for u, name := range names {
		if h, ok := got[u]; ok {
			t.Errorf("%s: fields given: %v", name, h)
		}
	}
}

// A pool that does not limit header reading, as webmail's, never waits for its weight.
func TestHeaderReadingUnlimited(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{1: plainMsg("Hi", "1@example.test", []person{{"Alice", "alice"}}, nil)}
	s := newHeaderServer(t, msgs)
	if !headerReading.TryAcquire(maxHeaderReading) {
		t.Fatal("header reading's weight is held")
	}
	defer headerReading.Release(maxHeaderReading)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.pool.Do(ctx, acct("pw"), func(c *Conn) error {
		if _, err := c.Messages("INBOX", []imap.UID{1}); err != nil {
			return err
		}
		_, err := c.BodySource("INBOX", 1, 1000)
		return err
	})
	if err != nil {
		t.Errorf("an unlimited pool waited: %v", err)
	}
}

// A message expunged between reading the flags and the headers leaves its conversation: the
// subject is the oldest message left's, the snippet and date the newest's, and a conversation
// with none left is not listed.
func TestSummariseExpunged(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	for u := imap.UID(1); u <= 6; u++ {
		msgs[u] = plainMsg(fmt.Sprintf("Subject %d", u), fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
	}
	for _, u := range []imap.UID{1, 4, 6} {
		m := msgs[u]
		m.gone = true
		msgs[u] = m
	}
	// 7 was expunged before its flags were read: the thread still names it.
	msgs[8] = plainMsg("Subject 8", "8@example.test", []person{{"Alice", "alice"}}, nil)
	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{{1, 2, 3}, {4}, {5, 6}, {7, 8}})
	if len(convs) != 3 || convs[2].ID != 8 || fmt.Sprint(convs[2].UIDs) != "[8]" {
		t.Errorf("thread of 7 and 8: %+v", convs[len(convs)-1])
	}
	convs = convs[:min(len(convs), 2)]
	if len(convs) != 2 {
		t.Fatalf("%d conversations: %+v", len(convs), convs)
	}
	a, c := convs[0], convs[1]
	if fmt.Sprint(a.UIDs) != "[2 3]" || a.ID != 2 || a.Count != 2 || a.Subject != "Subject 2" || len(a.Flags) != 2 || a.Snippet == "" {
		t.Errorf("first: %+v", a)
	}
	if fmt.Sprint(c.UIDs) != "[5]" || c.ID != 5 || c.Count != 1 || c.Subject != "Subject 5" || len(c.Flags) != 1 || c.Snippet == "" {
		t.Errorf("last: %+v", c)
	}
}

// A conversation is read with its newest limit messages, by arrival, and the number left out;
// the messages left out are never read past their flags and arrival.
func TestConversationNewest(t *testing.T) {
	for _, tt := range []struct{ n, limit, want, left int }{{100, 100, 100, 0}, {101, 100, 100, 1}, {101, 0, 101, 0}, {250, 100, 100, 150}} {
		msgs := map[imap.UID]fakeMsg{}
		for u := 1; u <= tt.n; u++ {
			msgs[imap.UID(u)] = plainMsg("Hi", fmt.Sprintf("%d@example.test", u), []person{{"Alice", "alice"}}, nil)
		}
		s := newHeaderServer(t, msgs)
		var got []Message
		var left int
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, left, err = c.Conversation("INBOX", 1, "", tt.limit)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		oldest := tt.n - tt.want + 1
		if len(got) != tt.want || left != tt.left || got[0].UID != imap.UID(oldest) || got[len(got)-1].UID != imap.UID(tt.n) {
			t.Errorf("%d messages, limit %d: %d read from %v, %d left", tt.n, tt.limit, len(got), got[0].UID, left)
		}
		read, _ := s.asked("BODYSTRUCTURE")
		for u := range read {
			if int(u) < oldest {
				t.Errorf("%d messages, limit %d: read the structure of %d, which was left out", tt.n, tt.limit, u)
				break
			}
		}
	}
}

// A Message-ID too long to be real is not kept for reply detection, which would skip it.
func TestSummariseLongMessageID(t *testing.T) {
	long := strings.Repeat("z", maxMessageIDLen+1) + "@example.test"
	s := newHeaderServer(t, map[imap.UID]fakeMsg{
		1: plainMsg("Hi", "1@example.test", []person{{"Alice", "alice"}}, nil),
		2: plainMsg("Hi", long, []person{{"Alice", "alice"}}, nil),
	})
	convs := s.summarise(t, [][]imap.UID{{1, 2}})
	if len(convs) != 1 || fmt.Sprint(convs[0].MessageIDs) != "[1@example.test]" {
		t.Errorf("message ids: %d kept", len(convs[0].MessageIDs))
	}
}

// A header the server cut inside a field's name leaves a last line with no colon. That field
// may be a later Message-ID, date, subject or address list, so the copies before it are not
// taken as final: the Message-ID and date are left out, the subject is only the cut mark, and
// the lists are marked cut.
func TestCutInFieldName(t *testing.T) {
	build := func(tail string) []byte {
		head := "Message-ID: <forged@example.test>\r\nDate: Mon, 2 Nov 2026 10:30:00 +0000\r\nSubject: forged\r\nFrom: a@example.test\r\n"
		pad := maxEnvelopeBytes - len(head) - len("X-Pad: \r\n") - len(tail)
		return []byte(head + "X-Pad: " + strings.Repeat("p", pad) + "\r\n" + tail)
	}
	raw := build("Messa")
	if len(raw) != maxEnvelopeBytes {
		t.Fatalf("built %d bytes", len(raw))
	}
	subject, cut, id, date := shortHeadline(raw)
	if subject != CutMark || !cut || id != "" || !date.IsZero() {
		t.Errorf("cut in a name: subject %q cut %v, id %q, date %v", subject, cut, id, date)
	}
	if addrs, cut := addressField(raw, "From"); len(addrs) != 1 || !cut {
		t.Errorf("cut in a name: From %v, cut %v", addrs, cut)
	}
	// A cut inside a value is as before.
	raw = build("X-Other: v")
	if subject, cut, id, _ := shortHeadline(raw); subject != "forged" || cut || id != "forged@example.test" {
		t.Errorf("cut in another field's value: subject %q cut %v, id %q", subject, cut, id)
	}
	if _, cut := addressField(raw, "From"); cut {
		t.Error("cut in another field's value: From marked cut")
	}
}

// A message whose Message-ID or In-Reply-To passes maxIDFields is never read as ENVELOPE, whose
// parsing of a long comment takes time in the square of its length: the stamp's probe sends it
// to HEADER.FIELDS, where its Message-ID is read in linear time. Others still use ENVELOPE.
func TestLongIDsNotEnvelope(t *testing.T) {
	alice, bob := []person{{"Alice", "alice"}}, []person{{"Bob", "bob"}}
	comment := " (" + strings.Repeat("a", 30<<10) + ")"
	longID := plainMsg("Long id", "long@example.test", alice, bob)
	longID.header = strings.Replace(longID.header, "<long@example.test>", "<long@example.test>"+comment, 1)
	longID.envelope = `(NIL "never asked for" NIL NIL NIL NIL NIL NIL NIL NIL)`
	longReply := plainMsg("Long reply", "reply@example.test", bob, alice)
	longReply.header += "In-Reply-To: <long@example.test>" + comment + "\r\n"
	longReply.envelope = longID.envelope
	edge := plainMsg("Edge", "edge@example.test", alice, nil)
	edge.header += "In-Reply-To: <x@example.test> (" + strings.Repeat("e", 900) + ")\r\n"
	msgs := map[imap.UID]fakeMsg{
		1: plainMsg("Lunch", "1@example.test", alice, bob),
		2: longID,
		3: longReply,
		4: edge,
	}
	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{{1}, {2}, {3}, {4}})
	if asked, _ := s.asked("ENVELOPE"); asked[2] || asked[3] || !asked[1] || !asked[4] {
		t.Errorf("asked for ENVELOPE of %v, want 1 and 4", asked)
	}
	byUID := map[imap.UID]Conversation{}
	for _, c := range convs {
		byUID[c.UIDs[0]] = c
	}
	if c := byUID[2]; c.Subject != "Long id" || len(c.Participants) == 0 {
		t.Errorf("long Message-ID: %+v", c)
	}
	if c := byUID[3]; c.Subject != "Long reply" {
		t.Errorf("long In-Reply-To: %+v", c)
	}
	var msgsRead []Message
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		if _, err := c.Client.Select("INBOX", nil).Wait(); err != nil {
			return err
		}
		msgsRead, err = c.messages("INBOX", []imap.UID{2, 3})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgsRead) != 2 || msgsRead[0].messageID != "long@example.test" || msgsRead[0].Subject != "Long id" {
		t.Errorf("messages read: %+v", msgsRead)
	}
}

// BODYSTRUCTURE gives the envelope of every attached message, whose Message-ID and In-Reply-To
// go-imap parses with go-message whatever their length: ten attached messages, each with a
// 60 KiB comment in both, list in well under a second. go-message v0.18.2 took about a second
// a field.
func TestAttachedEnvelopeCommentsLinear(t *testing.T) {
	alice, bob := []person{{"Alice", "alice"}}, []person{{"Bob", "bob"}}
	comment := " (" + strings.Repeat("c", 60<<10) + ")"
	var parts strings.Builder
	parts.WriteString(`("text" "plain" ("charset" "utf-8") NIL NIL "7bit" 2 1 NIL NIL NIL NIL)`)
	for n := range 10 {
		env := fmt.Sprintf(`(NIL "inner" NIL NIL NIL NIL NIL NIL "<p%d@example.org>%s" "<inner%d@example.org>%s")`, n, comment, n, comment)
		fmt.Fprintf(&parts, `("message" "rfc822" NIL NIL NIL "7bit" 100 %s ("text" "plain" ("charset" "utf-8") NIL NIL "7bit" 2 1 NIL NIL NIL NIL) 5 NIL NIL NIL NIL)`, env)
	}
	att := plainMsg("Attached", "att@example.test", alice, bob)
	att.structure = "(" + parts.String() + ` "mixed" ("boundary" "b") NIL NIL NIL)`
	s := newHeaderServer(t, map[imap.UID]fakeMsg{1: att, 2: plainMsg("Lunch", "2@example.test", bob, alice)})
	start := time.Now()
	convs := s.summarise(t, [][]imap.UID{{1}, {2}})
	took := time.Since(start)
	if read, _ := s.asked("BODYSTRUCTURE"); !read[1] {
		t.Fatal("the structure was not read")
	}
	if len(convs) != 2 {
		t.Fatalf("%d conversations", len(convs))
	}
	if took > 2*time.Second {
		t.Errorf("listing took %v", took)
	}
}
