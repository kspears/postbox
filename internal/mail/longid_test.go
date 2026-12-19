package mail

import (
	"context"
	"fmt"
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

