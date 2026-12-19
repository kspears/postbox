package mail

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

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
