package mail

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

// replyMsg is a message with Message-ID id that answers parent, dated date (an RFC 5322 date).
func replyMsg(id, parent, date string) fakeMsg {
	h := "From: Alice <alice@example.test>\r\nSubject: Re: Hi\r\nMessage-ID: <" + id + ">\r\n"
	irt := "NIL"
	if parent != "" {
		h += "In-Reply-To: <" + parent + ">\r\nReferences: <" + parent + ">\r\n"
		irt = fmt.Sprintf("%q", "<"+parent+">")
	}
	from := envList([]person{{"Alice", "alice"}})
	return fakeMsg{
		header:   h,
		envelope: fmt.Sprintf(`(%q "Re: Hi" %s %s %s NIL NIL NIL %s %q)`, date, from, from, from, irt, "<"+id+">"),
	}
}

const testDate = "Wed, 16 Dec 2026 10:00:00 +0000"

// Message-IDs too long to be real ones, or many long ones together, keep every reply search
// under the server's line limit: the conversation reads, with the owner's reply, and the
// replies are found.
func TestLongMessageIDs(t *testing.T) {
	for _, tt := range []struct{ n, size int }{{3, 24_000}, {20, 3_500}, {20, 980}, {40, 980}} {
		name := fmt.Sprintf("%d of %d", tt.n, tt.size)
		inbox := map[imap.UID]fakeMsg{1: replyMsg("root@example.test", "", testDate)}
		ids := []string{"root@example.test"}
		for i := range tt.n {
			id := fmt.Sprintf("%d%s@example.test", i, strings.Repeat("z", tt.size))
			inbox[imap.UID(i+2)] = replyMsg(id, "root@example.test", testDate)
			ids = append(ids, id)
		}
		sent := map[imap.UID]fakeMsg{1: replyMsg("reply@example.test", "root@example.test", testDate)}
		s := newMailServer(t, inbox, sent)
		var got []Message
		var answered map[string]bool
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			if got, _, err = c.Conversation("INBOX", 1, "Sent", 100); err != nil {
				return err
			}
			answered, err = c.AnsweredIn("Sent", ids)
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != tt.n+2 || !answered["root@example.test"] {
			t.Errorf("%s: %d messages read, root answered %v", name, len(got), answered["root@example.test"])
		}
		for _, n := range s.searches {
			if n > maxCommandLine/2 {
				t.Errorf("%s: a search of %d bytes, past half the line limit", name, n)
			}
		}
	}
}

// The newest messages of a long conversation are picked from the folder by arrival; the
// owner's replies from Sent come on top, the newest maxConversationReplies of them by arrival,
// so a sender's dates cannot push them out, and the older ones are never read.
func TestConversationNewestReplies(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		n, replies              int
		date                    string
		want, left, wantReplies int
	}{
		{"dated 2099", 100, 3, "Fri, 1 Jan 2099 10:00:00 +0000", 103, 0, 3},
		{"101 and a reply", 101, 1, testDate, 101, 1, 1},
		{"many replies", 2, 150, testDate, 2 + maxConversationReplies, 0, maxConversationReplies},
	} {
		inbox := map[imap.UID]fakeMsg{}
		for u := 1; u <= tt.n; u++ {
			inbox[imap.UID(u)] = replyMsg(fmt.Sprintf("%d@example.test", u), "", tt.date)
		}
		newest := fmt.Sprintf("%d@example.test", tt.n)
		sent := map[imap.UID]fakeMsg{}
		for u := 1; u <= tt.replies; u++ {
			sent[imap.UID(u)] = replyMsg(fmt.Sprintf("reply%d@example.test", u), newest, testDate)
		}
		s := newMailServer(t, inbox, sent)
		var got []Message
		var left int
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, left, err = c.Conversation("INBOX", 1, "Sent", 100)
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		replies := 0
		for _, m := range got {
			if m.Folder == "Sent" {
				replies++
				if int(m.UID) <= tt.replies-maxConversationReplies {
					t.Errorf("%s: an older reply, %d, was kept", tt.name, m.UID)
				}
			}
		}
		if len(got) != tt.want || left != tt.left || replies != tt.wantReplies {
			t.Errorf("%s: %d messages, %d left, %d replies; want %d, %d, %d", tt.name, len(got), left, replies, tt.want, tt.left, tt.wantReplies)
		}
		if tt.replies <= maxConversationReplies {
			continue
		}
		read, _ := s.asked("BODYSTRUCTURE")
		for u := range read {
			if int(u) > tt.n && int(u) <= tt.replies-maxConversationReplies {
				t.Errorf("%s: read the structure of reply %d, which was left out", tt.name, u)
				break
			}
		}
	}
}

// With a limit, the owner's replies are searched for every kept message, not only the newest
// twenty: twenty newer messages do not hide a reply to an older one.
func TestConversationRepliesToEveryKept(t *testing.T) {
	for _, tt := range []struct{ n, parent int }{{21, 1}, {100, 1}, {150, 51}} {
		inbox := map[imap.UID]fakeMsg{}
		for u := 1; u <= tt.n; u++ {
			inbox[imap.UID(u)] = replyMsg(fmt.Sprintf("%d@example.test", u), "", testDate)
		}
		sent := map[imap.UID]fakeMsg{1: replyMsg("mine@example.test", fmt.Sprintf("%d@example.test", tt.parent), testDate)}
		s := newMailServer(t, inbox, sent)
		var got []Message
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, _, err = c.Conversation("INBOX", 1, "Sent", 100)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(got, func(m Message) bool { return m.messageID == "mine@example.test" }) {
			t.Errorf("%d messages: the reply to message %d is missing", tt.n, tt.parent)
		}
	}
}

// AnsweredIn reads only the In-Reply-To field of the Sent messages its searches find, through
// the bounded header path, never their whole ENVELOPE.
func TestAnsweredInReadsInReplyTo(t *testing.T) {
	inbox := map[imap.UID]fakeMsg{1: replyMsg("root@example.test", "", testDate)}
	sent := map[imap.UID]fakeMsg{
		1: replyMsg("reply@example.test", "root@example.test", testDate),
		2: replyMsg("other@example.test", "elsewhere@example.test", testDate),
	}
	s := newMailServer(t, inbox, sent)
	var answered map[string]bool
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		answered, err = c.AnsweredIn("Sent", []string{"root@example.test", "elsewhere@example.test", "none@example.test"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !answered["root@example.test"] || !answered["elsewhere@example.test"] || answered["none@example.test"] {
		t.Errorf("answered %v", answered)
	}
	if read, _ := s.asked("ENVELOPE"); len(read) > 0 {
		t.Errorf("read the ENVELOPE of %v", read)
	}
}

// headerMsg is a message with Message-ID id whose header carries extra, as the fields that name
// what it answers, written as a sender may write them.
func headerMsg(id, extra string) fakeMsg {
	m := replyMsg(id, "", testDate)
	m.header += extra
	return m
}

// The mail server's search for replies finds every Sent message that shares a word with a
// Message-ID of the conversation (see search). Only those whose In-Reply-To or References name
// one exactly are replies: a stranger's message whose Message-ID is all common words shows none
// of the owner's replies, and a real thread keeps its real reply however many others match.
func TestRepliesVerified(t *testing.T) {
	sent := map[imap.UID]fakeMsg{
		1: replyMsg("a@mail.example.com", "x1@shop.example.com", testDate),
		2: replyMsg("b@mail.example.com", "x2@bank.example.com", testDate),
		3: replyMsg("c@mail.example.com", "x3@doctor.example.com", testDate),
	}
	stranger := map[imap.UID]fakeMsg{1: replyMsg("com@[com]", "", testDate)}
	for _, limit := range []int{100, 0} {
		s := newMailServer(t, stranger, sent)
		var got []Message
		var answered map[string]bool
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			if got, _, err = c.Conversation("INBOX", 1, "Sent", limit); err != nil {
				return err
			}
			answered, err = c.AnsweredIn("Sent", []string{"com@[com]"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || answered["com@[com]"] {
			t.Errorf("limit %d: the stranger's conversation reads %d messages, answered %v", limit, len(got), answered)
		}
		if len(s.searches) == 0 {
			t.Errorf("limit %d: no search was made", limit)
		}
	}

	// A real thread, joined by the stranger's message, with the owner's real reply first in Sent
	// and 150 others after it that share its words.
	thread := map[imap.UID]fakeMsg{
		1: replyMsg("root@example.com", "", testDate),
		2: headerMsg("com@[com]", "References: <root@example.com>\r\n"),
	}
	many := map[imap.UID]fakeMsg{1: replyMsg("mine@example.com", "root@example.com", testDate)}
	for u := 2; u <= 151; u++ {
		many[imap.UID(u)] = replyMsg(fmt.Sprintf("other%d@example.com", u), fmt.Sprintf("x%d@example.com", u), testDate)
	}
	for _, limit := range []int{100, 0} {
		s := newMailServer(t, thread, many)
		var got []Message
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, _, err = c.Conversation("INBOX", 1, "Sent", limit)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		var replies []string
		for _, m := range got {
			if m.Folder == "Sent" {
				replies = append(replies, m.messageID)
			}
		}
		if !slices.Equal(replies, []string{"mine@example.com"}) {
			t.Errorf("limit %d: replies %d, want only the real one: %.3v", limit, len(replies), replies)
		}
		read, _ := s.asked("BODYSTRUCTURE")
		for u := range read {
			if u > 2 { // Sent's 2 and up are the others; INBOX has 1 and 2
				t.Errorf("limit %d: read the structure of %d, which answers something else", limit, u)
				break
			}
		}
	}
}

// What a message answers is read from In-Reply-To and References as a mail parser reads them:
// an id in a comment or after a phrase is not one it names.
func TestRepliesParsed(t *testing.T) {
	inbox := map[imap.UID]fakeMsg{1: replyMsg("a@example.test", "", testDate)}
	sent := map[imap.UID]fakeMsg{
		1: headerMsg("r1@example.test", "In-Reply-To: <a@example.test> (related <b@example.test>)\r\n"),
		2: headerMsg("r2@example.test", "In-Reply-To: Your message of Monday <c@example.test>\r\n"),
		3: headerMsg("r3@example.test", "In-Reply-To:\r\n <d@example.test>\r\n <e@example.test>\r\n"),
	}
	s := newMailServer(t, inbox, sent)
	var answered map[string]bool
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		answered, err = c.AnsweredIn("Sent", []string{"a@example.test", "b@example.test", "c@example.test", "d@example.test", "e@example.test"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"a@example.test": true, "d@example.test": true, "e@example.test": true}
	if !maps.Equal(answered, want) {
		t.Errorf("answered %v, want %v", answered, want)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.opened, "SELECT Sent") {
		t.Errorf("Sent was opened read-write: %v", s.opened)
	}
}

// Thousands of false hits are read a batch at a time, never all their fields at once.
func TestRepliesManyHits(t *testing.T) {
	for _, tt := range []struct{ n, size int }{{5000, 0}, {64, 30 << 10}} {
		inbox := map[imap.UID]fakeMsg{1: replyMsg("com@[com]", "", testDate)}
		sent := map[imap.UID]fakeMsg{}
		for u := 1; u <= tt.n; u++ {
			sent[imap.UID(u)] = headerMsg(fmt.Sprintf("r%d@example.com", u),
				fmt.Sprintf("In-Reply-To: <x%d@example.com>\r\nReferences: <%s@example.com>\r\n", u, strings.Repeat("y", tt.size)))
		}
		s := newMailServer(t, inbox, sent)
		var got []Message
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, _, err = c.Conversation("INBOX", 1, "Sent", 100)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Errorf("%d hits of %d bytes: %d messages read, want the stranger's alone", tt.n, tt.size, len(got))
		}
		s.mu.Lock()
		for _, l := range s.log {
			if len(l.uids) > 1000 {
				t.Errorf("%d hits of %d bytes: one FETCH names %d messages", tt.n, tt.size, len(l.uids))
				break
			}
		}
		for _, l := range s.log {
			if strings.Contains(strings.Replace(l.items, idProbeItem, "", 1), "In-Reply-To") && (len(l.uids) > replyBatch || !strings.Contains(l.items, fmt.Sprintf("<0.%d>", replyFieldBytes))) {
				t.Errorf("%d hits of %d bytes: one read of the fields of %d messages: %s", tt.n, tt.size, len(l.uids), l.items)
				break
			}
		}
		s.mu.Unlock()
	}
}

// Reading reply search hits costs a bounded amount whatever the search finds: the newest
// maxReplyHits at most, each read once with no probe of its header's length first, and with a
// limit no more once that many replies are found. A genuine reply among the newest hits is
// found; an older one, past the cap, is not.
func TestRepliesBounded(t *testing.T) {
	stranger := map[imap.UID]fakeMsg{1: replyMsg("com@[com]", "", testDate)}
	real := map[imap.UID]fakeMsg{1: replyMsg("real@partner.org", "", testDate)}
	sent := map[imap.UID]fakeMsg{}
	n := 5000
	for u := 1; u <= n; u++ {
		sent[imap.UID(u)] = headerMsg(fmt.Sprintf("o%d@example.test", u),
			fmt.Sprintf("In-Reply-To: <real%d@partner.com>\r\nReferences: <com%d@partner.com>\r\n", u, u))
	}
	read := func(s *headerServer) (hits, probed int) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, l := range s.log {
			if strings.Contains(strings.Replace(l.items, idProbeItem, "", 1), "In-Reply-To") {
				hits += len(l.uids)
			}
			if strings.Contains(l.items, "RFC822.SIZE") {
				probed += len(l.uids)
			}
		}
		return hits, probed
	}
	conversation := func(inbox, sent map[imap.UID]fakeMsg, limit int) ([]Message, *headerServer) {
		s := newMailServer(t, inbox, sent)
		var got []Message
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, _, err = c.Conversation("INBOX", 1, "Sent", limit)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return got, s
	}
	for _, limit := range []int{100, 0} {
		got, s := conversation(stranger, sent, limit)
		// The conversation's own message is probed; no Sent hit is.
		if hits, probed := read(s); len(got) != 1 || hits > maxReplyHits || probed > 1 {
			t.Errorf("limit %d, stranger: %d messages, read the fields of %d hits, probed %d", limit, len(got), hits, probed)
		}
		newest := maps.Clone(sent)
		newest[imap.UID(n+1)] = replyMsg("s-real@example.test", "real@partner.org", testDate)
		if got, _ := conversation(real, newest, limit); len(got) != 2 || got[1].UID != imap.UID(n+1) {
			t.Errorf("limit %d: the newest reply is not found: %d messages", limit, len(got))
		}
		oldest := maps.Clone(sent)
		oldest[1] = replyMsg("s-real@example.test", "real@partner.org", testDate)
		if got, _ := conversation(real, oldest, limit); len(got) != 1 {
			t.Errorf("limit %d: a reply past the cap is found: %d messages", limit, len(got))
		}
	}

	// A stranger's id on the same list page as a real thread's does not crowd out the real
	// thread's reply, however old: the search is split until each part's hits can be read.
	old := maps.Clone(sent)
	old[1] = replyMsg("s-garden@example.test", "garden@plots.org", testDate)
	s := newMailServer(t, stranger, old)
	var answered map[string]bool
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		answered, err = c.AnsweredIn("Sent", []string{"com@[com]", "garden@plots.org"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	searches := len(s.searches)
	s.mu.Unlock()
	if !answered["garden@plots.org"] || answered["com@[com]"] || searches > maxReplySearches {
		t.Errorf("a page with a stranger: answered %v, %d searches", answered, searches)
	}

	// A thread whose replies are many: a limited read stops once it has its limit.
	sent = map[imap.UID]fakeMsg{}
	for u := 1; u <= 300; u++ {
		sent[imap.UID(u)] = replyMsg(fmt.Sprintf("r%d@example.test", u), "real@partner.org", testDate)
	}
	got, s := conversation(real, sent, 100)
	if hits, _ := read(s); len(got) != 101 || got[len(got)-1].UID != 300 || hits > 100+replyBatch {
		t.Errorf("many replies: %d messages, the last %d, %d hits read", len(got), got[len(got)-1].UID, hits)
	}
}

// A sender who received the owner's reply knows its Message-ID and can send a message that
// carries it. A limited read keeps both, each under its own folder and uid, so the forgery
// cannot stand in for the real reply. Webmail keeps the folder's message alone, as before.
func TestConversationSameIDReply(t *testing.T) {
	inbox := map[imap.UID]fakeMsg{
		1: replyMsg("root@example.test", "", testDate),
		2: replyMsg("mine@example.test", "root@example.test", testDate),
	}
	sent := map[imap.UID]fakeMsg{1: replyMsg("mine@example.test", "root@example.test", testDate)}
	for _, tt := range []struct {
		limit int
		want  []string
	}{{100, []string{"INBOX 1", "INBOX 2", "Sent 1"}}, {0, []string{"INBOX 1", "INBOX 2"}}} {
		s := newMailServer(t, inbox, sent)
		var got []Message
		err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
			got, _, err = c.Conversation("INBOX", 1, "Sent", tt.limit)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		var where []string
		for _, m := range got {
			where = append(where, fmt.Sprintf("%s %d", m.Folder, m.UID))
		}
		slices.Sort(where)
		if !slices.Equal(where, tt.want) {
			t.Errorf("limit %d: %v, want %v", tt.limit, where, tt.want)
		}
	}
}

// The hits chosen are read newest first, so a limited read that stops early keeps the newest
// replies, even when they come from the larger of two results.
func TestRepliesNewestFirst(t *testing.T) {
	var msgs []Message
	for i := 1; i <= 21; i++ {
		msgs = append(msgs, Message{messageID: fmt.Sprintf("m%d@d%d", i, i)})
	}
	sent := map[imap.UID]fakeMsg{}
	for u := 1; u <= 150; u++ {
		sent[imap.UID(u)] = replyMsg(fmt.Sprintf("old%d@example.test", u), "m21@d21", testDate)
	}
	for u := 1000; u < 1200; u++ {
		sent[imap.UID(u)] = replyMsg(fmt.Sprintf("new%d@example.test", u), "m1@d1", testDate)
	}
	s := newMailServer(t, map[imap.UID]fakeMsg{}, sent)
	var got []Message
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.repliesIn("Sent", msgs, 100)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < 100 || got[len(got)-1].UID != 1199 || got[0].UID < 1000 {
		t.Errorf("%d replies, the newest kept is not the newest there is: %v", len(got), got[len(got)-1].UID)
	}
}

// A search's result is kept as its count and its newest maxReplyHits hits, apart from the
// server's answer.
func TestNewestHits(t *testing.T) {
	uids := make([]imap.UID, 5000)
	for i := range uids {
		uids[i] = imap.UID(i + 1)
	}
	r := newestHits(uids)
	if r.found != 5000 || len(r.newest) != maxReplyHits || r.newest[0] != 5000 || r.newest[maxReplyHits-1] != 4001 {
		t.Errorf("found %d, kept %d, %d to %d", r.found, len(r.newest), r.newest[0], r.newest[len(r.newest)-1])
	}
	if uids[0] != 1 {
		t.Error("the server's answer was changed")
	}
	// What is kept holds no more memory than its own hits: of 4,000,000 hits (16 MB, and as
	// much again sorted), what stays reachable is about 4 KB.
	big := make([]imap.UID, 4_000_000)
	for i := range big {
		big[i] = imap.UID(i + 1)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	kept := newestHits(big)
	big = nil
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc) + 16_000_000; grown > 1<<20 {
		t.Errorf("keeping %d hits holds %d bytes", len(kept.newest), grown)
	}
	runtime.KeepAlive(kept)
}

// A panic while a batch of reply hits is read gives its weight back.
func TestReplyReadingReleased(t *testing.T) {
	sent := map[imap.UID]fakeMsg{}
	var batch []imap.UID
	for u := imap.UID(1); u <= replyBatch; u++ {
		sent[u] = replyMsg(fmt.Sprintf("r%d@example.test", u), "real@partner.org", testDate)
		batch = append(batch, u)
	}
	s := newMailServer(t, map[imap.UID]fakeMsg{}, sent)
	s.pool.LimitHeaderReading = true
	want := map[string]string{"real@partner.org": "real@partner.org"}
	fields := []string{"In-Reply-To", "References"}
	for range maxHeaderReading/(replyBatch*replyFieldBytes) + 1 {
		func() {
			defer func() { recover() }()
			// Should a panic keep the weight, a later call waits only this long.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			s.pool.Do(ctx, acct("pw"), func(c *Conn) error {
				if _, err := c.Client.Select("Sent", nil).Wait(); err != nil {
					return err
				}
				return c.replyWeighed(batch, headerPart(0, replyFieldBytes, fields...), fields, want, func(imap.UID, string) { panic("each") })
			})
		}()
	}
	if !headerReading.TryAcquire(maxHeaderReading) {
		t.Fatal("a panic kept reply reading's weight")
	}
	headerReading.Release(maxHeaderReading)
}

// A page whose threads hold thousands of scattered UIDs, and a conversation of thousands, are
// read a thousand UIDs a command at most, so no command passes the server's line and the
// arrival dates and header lengths are not held for all of them at once.
func TestHugeThreads(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var thread []imap.UID
	for i := range 5000 {
		u := imap.UID(100_000_000 + 2*i)
		msgs[u] = plainMsg("Hi", fmt.Sprintf("h%d@example.test", i), []person{{"Alice", "alice"}}, nil)
		thread = append(thread, u)
	}
	most := func(s *headerServer) int {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 0
		for _, l := range s.log {
			n = max(n, len(l.uids))
		}
		return n
	}
	s := newHeaderServer(t, msgs)
	if convs := s.summarise(t, [][]imap.UID{thread}); len(convs) != 1 || most(s) > 1000 {
		t.Errorf("summarise: %d conversations, %d UIDs in one FETCH", len(convs), most(s))
	}
	s = newMailServer(t, msgs, map[imap.UID]fakeMsg{})
	var got []Message
	var left int
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, left, err = c.Conversation("INBOX", thread[0], "Sent", 100)
		return err
	})
	if err != nil || len(got) != 100 || left != 4900 || most(s) > 1000 {
		t.Errorf("conversation: %v, %d messages, %d left, %d UIDs in one FETCH", err, len(got), left, most(s))
	}
}

// A conversation's every message gets the cheap stamp, so its count, unread, flagged and date
// stay exact, but only its oldest message and its newest listNewest by arrival have their
// header probed and their header fields and structure read: the subject comes from the oldest,
// the snippet from the newest, and the participants and Message-IDs from those.
func TestListReadsOldestAndNewest(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var thread []imap.UID
	for u := imap.UID(1); u <= 2000; u++ {
		m := plainMsg(fmt.Sprintf("Subject %d", u), fmt.Sprintf("m%d@example.test", u), []person{{fmt.Sprintf("P%d", u), fmt.Sprintf("p%d", u)}}, nil)
		m.size = 40 << 10 // larger than maxEnvelopeBytes, so its header is probed
		msgs[u] = m
		thread = append(thread, u)
	}
	// The fake server's arrival, as its INTERNALDATE gives it, then the UID.
	arrival := func(u imap.UID) int { return int((10+u/60%14)*60 + u%60) }
	byArrival := slices.Clone(thread)
	slices.SortFunc(byArrival, func(a, b imap.UID) int { return cmp.Or(cmp.Compare(arrival(a), arrival(b)), cmp.Compare(a, b)) })
	want := map[imap.UID]bool{byArrival[0]: true}
	for _, u := range byArrival[len(byArrival)-listNewest:] {
		want[u] = true
	}

	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{thread})
	if len(convs) != 1 {
		t.Fatalf("%d conversations", len(convs))
	}
	c := convs[0]
	if c.Count != 2000 || len(c.UIDs) != 2000 || len(c.Flags) != 2000 {
		t.Errorf("count %d, %d UIDs, %d flags; want 2000", c.Count, len(c.UIDs), len(c.Flags))
	}
	if c.Subject != fmt.Sprintf("Subject %d", byArrival[0]) {
		t.Errorf("subject %q, want the oldest's", c.Subject)
	}
	if flagged, _ := s.asked("FLAGS"); len(flagged) != 2000 {
		t.Errorf("flags read for %d messages", len(flagged))
	}
	for _, item := range []string{"HEADER]<4096", "ENVELOPE"} {
		if got, _ := s.asked(item); !maps.Equal(got, want) {
			t.Errorf("%s read for %d messages, want the oldest and newest %d", item, len(got), listNewest)
		}
	}
	var people []string
	for u := range want {
		people = append(people, fmt.Sprintf("p%d@example.test", u))
	}
	var got []string
	for _, p := range c.Participants {
		got = append(got, p.Email)
	}
	slices.Sort(people)
	slices.Sort(got)
	if !slices.Equal(got, people) {
		t.Errorf("%d participants, want the %d of the oldest and newest", len(got), len(people))
	}
	if len(c.MessageIDs) != len(want) {
		t.Errorf("%d Message-IDs, want %d", len(c.MessageIDs), len(want))
	}
}

// A conversation of listNewest+1 messages or fewer is read whole, as before the bound.
func TestListSmallConversationsWhole(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var threads [][]imap.UID
	u := imap.UID(1)
	for _, n := range []int{1, 2, 50, listNewest, listNewest + 1} {
		var th []imap.UID
		for range n {
			msgs[u] = plainMsg(fmt.Sprintf("S%d", u), fmt.Sprintf("m%d@example.test", u), []person{{fmt.Sprintf("P%d", u), fmt.Sprintf("p%d", u)}}, nil)
			th = append(th, u)
			u++
		}
		threads = append(threads, th)
	}
	bounded := newHeaderServer(t, msgs).summarise(t, threads)
	defer func(n int) { listNewest = n }(listNewest)
	listNewest = 1 << 30
	whole := newHeaderServer(t, msgs).summarise(t, threads)
	a, _ := json.Marshal(bounded)
	b, _ := json.Marshal(whole)
	if !bytes.Equal(a, b) {
		t.Errorf("bounded and whole differ:\n%s\n%s", a, b)
	}
}

// Only a message larger than maxEnvelopeBytes has its header probed; a smaller one's header is
// placed by its size, and read as ENVELOPE either way.
func TestSmallMessagesNotProbed(t *testing.T) {
	msgs := map[imap.UID]fakeMsg{}
	var uids []imap.UID
	for u := imap.UID(1); u <= 40; u++ {
		m := plainMsg("Hi", fmt.Sprintf("m%d@example.test", u), []person{{"A", "a"}}, nil)
		if u%2 == 0 {
			m.size = maxEnvelopeBytes + 1
		}
		msgs[u] = m
		uids = append(uids, u)
	}
	s := newHeaderServer(t, msgs)
	var stamps map[imap.UID]stamp
	err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		if _, err := c.Client.Select("INBOX", nil).Wait(); err != nil {
			return err
		}
		stamps, err = c.stamps(uids, true)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	probed, _ := s.asked("HEADER]<4096")
	for _, u := range uids {
		if probed[u] != (u%2 == 0) {
			t.Errorf("UID %d (size %d) probed: %v", u, msgs[u].size, probed[u])
		}
		if stamps[u].header != 4096 {
			t.Errorf("UID %d: header at %d, want 4096", u, stamps[u].header)
		}
	}
}
