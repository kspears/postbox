package mail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// These tests check that the copy of go-imap in third_party/go-imap is the one built
// (third_party/go-imap/POSTBOX.md). The structures are as dovecot 2.4.5 gives them.

// around lists a message of the given structure, ENVELOPE and further header fields between two
// ordinary ones, and returns its server and it as the list and a conversation show it.
func around(t *testing.T, structure, envelope, fields string) (*headerServer, Conversation, Message) {
	t.Helper()
	msgs := map[imap.UID]fakeMsg{}
	for u, id := range map[imap.UID]string{1: "1@example.test", 2: "2@example.test", 3: "3@example.test"} {
		msgs[u] = plainMsg("Hi", id, []person{{"Alice", "alice"}}, []person{{"Bob", "bob"}})
	}
	odd := msgs[2]
	odd.structure = structure
	odd.header += fields
	if envelope != "" {
		odd.envelope = envelope
	}
	msgs[2] = odd
	s := newHeaderServer(t, msgs)
	convs := s.summarise(t, [][]imap.UID{{1}, {2}, {3}})
	if len(convs) != 3 || convs[0].Snippet != "Hi" || convs[2].Snippet != "Hi" {
		t.Fatalf("the list lost a message: %+v", convs)
	}
	for _, c := range convs {
		if c.Subject != "Hi" || len(c.Participants) != 1 || c.Participants[0].Name != "Alice" {
			t.Errorf("listed as %+v", c)
		}
	}
	var got []Message
	if err := s.pool.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		got, err = c.Messages("INBOX", []imap.UID{1, 2, 3})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !got[0].HasBody || !got[2].HasBody || got[0].Unreadable || got[2].Unreadable {
		t.Fatalf("messages: %+v", got)
	}
	return s, convs[1], got[1]
}

const plainPart = `("text" "plain" ("charset" "us-ascii") NIL NIL "7bit" 7 1 NIL NIL NIL NIL)`

func TestStructuresParsed(t *testing.T) {
	for _, tt := range []struct {
		name, structure string
		body            bool
		attachments     []Attachment
	}{
		{
			"message/global described as a basic part",
			`(` + plainPart + `("message" "global" NIL NIL NIL "8bit" 120 NIL NIL NIL NIL) "mixed" ("boundary" "b") NIL NIL NIL)`,
			true, []Attachment{{Part: "2", Name: "attachment", Type: "message/global", Size: 120}},
		},
		{
			"message/global with an MD5 and a name",
			`(` + plainPart + `("message" "global" NIL NIL NIL "8bit" 120 "md5" ("attachment" ("filename" "a.eml")) NIL NIL) "mixed" ("boundary" "b") NIL NIL NIL)`,
			true, []Attachment{{Part: "2", Name: "a.eml", Type: "message/global", Size: 120}},
		},
		{
			"message/global with its envelope",
			`(` + plainPart + `("message" "global" NIL NIL NIL "8bit" 120 (NIL "in" NIL NIL NIL NIL NIL NIL NIL NIL) ` + plainPart + ` 5 NIL NIL NIL NIL) "mixed" ("boundary" "b") NIL NIL NIL)`,
			true, []Attachment{{Part: "2", Name: "message.eml", Type: "message/global", Size: 120}},
		},
		{
			"message/global as the whole message",
			`("message" "global" NIL NIL NIL "8bit" 120 NIL NIL NIL NIL)`,
			false, []Attachment{{Part: "1", Name: "attachment", Type: "message/global", Size: 120}},
		},
		{
			"parameters without a name",
			`(("text" "plain" ("" "x" "charset" "us-ascii") NIL NIL "7bit" 7 1 NIL NIL NIL NIL)("application" "pdf" ("" "") NIL NIL "7bit" 9 NIL ("attachment" ("" "x" "filename" "a.pdf")) NIL NIL) "mixed" ("boundary" "b" "" "x") NIL NIL NIL)`,
			true, []Attachment{{Part: "2", Name: "a.pdf", Type: "application/pdf", Size: 9}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, m := around(t, tt.structure, "", "")
			if m.Unreadable || m.HasBody != tt.body || !slices.Equal(m.Attachments, tt.attachments) {
				t.Errorf("unreadable %v, body %v, attachments %+v", m.Unreadable, m.HasBody, m.Attachments)
			}
		})
	}
}

// A structure or ENVELOPE that cannot be parsed costs its message alone. The strings hold what
// would end the value, or begin another answer, if they were not skipped as strings.
func TestUnparsedStructure(t *testing.T) {
	const tail = ` "a)b(\"c" {24}` + "\r\n)\r\n* 1 EXPUNGE\r\nt1 OK \r\n" + ` ((NIL) "x"))`
	const envelope = `(NIL (5)` + tail
	for name, structure := range map[string]string{
		"a number for a type":    `(("text" 5` + tail + ` "mixed")`,
		"a list for a size":      `("text" "plain" NIL NIL NIL "7bit" (1)` + tail,
		"a size out of range":    `("text" "plain" NIL NIL NIL "7bit" 99999999999` + tail,
		"a name without a value": `("text" "plain" ("a") NIL NIL "7bit" 1 1` + tail,
		"no list":                `NIL`,
	} {
		for _, with := range []struct{ name, envelope, fields string }{
			{"", "", ""},
			{" and its envelope", envelope, ""},
			{" and a header past ENVELOPE's limit", "", "X-Long: " + strings.Repeat("x", maxEnvelopeBytes) + "\r\n"},
			{" and a header past the fields' limit", "", "X-Long: " + strings.Repeat("x", maxFilteredHeader) + "\r\n"},
		} {
			t.Run(name+with.name, func(t *testing.T) {
				_, listed, m := around(t, structure, with.envelope, with.fields)
				if listed.Snippet != UnreadableText || !m.Unreadable || m.HasBody || len(m.Attachments) != 0 {
					t.Errorf("snippet %q, unreadable %v, body %v, attachments %+v", listed.Snippet, m.Unreadable, m.HasBody, m.Attachments)
				}
				if m.Subject != "Hi" || len(m.From) != 1 || len(m.To) != 1 {
					t.Errorf("subject %q, from %v, to %v", m.Subject, m.From, m.To)
				}
			})
		}
	}
	// A reply says that the text could not be read, and a copy that must hold every file is refused.
	t.Run("answered", func(t *testing.T) {
		s, _, _ := around(t, `("text" 5`+tail, "", "")
		if err := s.pool.Do(t.Context(), acct("pw"), func(c *Conn) error {
			for _, whole := range []bool{false, true} {
				f, err := c.FetchOriginal("INBOX", 2, whole)
				if err != nil {
					return err
				}
				o, err := f.Read(false)
				if whole && !errors.Is(err, ErrUnclear) || !whole && (err != nil || o.Text != UnreadableText) {
					t.Errorf("whole %v: %+v, %v", whole, o, err)
				}
			}
			src, err := c.BodySource("INBOX", 2, 1000)
			if !src.Unreadable || src.Text != UnreadableText {
				t.Errorf("source %+v", src)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
	// The header fields are read apart from an ENVELOPE that cannot be parsed.
	t.Run("envelope", func(t *testing.T) {
		_, _, m := around(t, "", envelope, "")
		if m.Unreadable || !m.HasBody || m.Subject != "Hi" || len(m.From) != 1 || len(m.To) != 1 || m.messageID != "2@example.test" {
			t.Errorf("%+v", m)
		}
	})
}

// Dovecot nests the lists of a THREAD answer at most 1,003 deep, however long a chain of replies is.
func TestDeepThread(t *testing.T) {
	const depth = 1003
	answer := "* THREAD " + strings.Repeat("(1 (2)", depth-1) + "(3)" + strings.Repeat(")", depth-1) + "\r\n"
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		if strings.Contains(line, " THREAD ") {
			return answer + tag + " OK\r\n", false
		}
		return tag + " OK\r\n", false
	})
	pool := NewPool(t.Context(), testServer(addr), (&clock.Clock{}).Now)
	if err := pool.Do(t.Context(), acct("pw"), func(c *Conn) error {
		threads, err := c.threads()
		if err == nil && (len(threads) != 1 || len(threads[0]) != 2*depth-1) {
			t.Errorf("%d threads", len(threads))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
