package mailmcp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/compose"
	pbmail "github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// bodyHandler is a Handler in front of a scripted mail server holding one HTML message, uid 7
// in the Inbox, whose body is html.
func bodyHandler(t *testing.T, html string) *Handler {
	t.Helper()
	return scriptedHandler(t, html, "m7@example.test")
}

// refusedMessage, given as the HTML, makes the scripted server refuse the message's header
// fields and structure.
const refusedMessage = "refused"

// scriptedHandler is bodyHandler for a message whose Message-ID is messageID.
func scriptedHandler(t *testing.T, html, messageID string) *Handler {
	t.Helper()
	partial := regexp.MustCompile(`BODY\.PEEK\[TEXT\]<0\.(\d+)>`)
	structure := fmt.Sprintf(`("text" "html" ("charset" "utf-8") NIL NIL "8bit" %d 1 NIL NIL NIL NIL)`, len(html))
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case verb != "UID":
			return tag + " OK\r\n", false
		case html == refusedMessage && strings.Contains(line, "BODYSTRUCTURE"):
			return tag + " NO [SERVERBUG] cannot read it\r\n", false
		case strings.Contains(line, "ENVELOPE"):
			return `* 1 FETCH (UID 7 FLAGS (\Seen) INTERNALDATE "16-Dec-2026 10:00:00 +0000" ` +
				`ENVELOPE ("Wed, 16 Dec 2026 10:00:00 +0000" "Long news" (("Alice" NIL "alice" "example.test")) NIL NIL ` +
				`(("Bob" NIL "bob" "example.test")) NIL NIL NIL "<` + messageID + `>") BODYSTRUCTURE ` + structure + ")\r\n" +
				tag + " OK done\r\n", false
		case strings.Contains(line, "BODY.PEEK[HEADER]<"): // the header is short
			return `* 1 FETCH (UID 7 FLAGS (\Seen) INTERNALDATE "16-Dec-2026 10:00:00 +0000")` + "\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "HEADER.FIELDS"):
			fields := line[strings.Index(line, "HEADER.FIELDS") : strings.Index(line, ")]")+1]
			return "* 1 FETCH (UID 7 BODY[" + fields + "]<0> {2}\r\n\r\n)\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return "* 1 FETCH (UID 7 BODYSTRUCTURE " + structure + ")\r\n" + tag + " OK done\r\n", false
		case partial.MatchString(line):
			var n int
			fmt.Sscan(partial.FindStringSubmatch(line)[1], &n)
			body := html[:min(n, len(html))]
			return fmt.Sprintf("* 1 FETCH (UID 7 BODY[TEXT]<0> {%d}\r\n%s)\r\n%s OK done\r\n", len(body), body, tag), false
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	server := &pbmail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}
	pool := pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-mcp")
	return NewHandler(t.Context(), Config{Folder: DefaultFolder}, pool, clk)
}

func readOne(t *testing.T, h *Handler, offset int) messageOut {
	t.Helper()
	res, err := h.readConversation(t.Context(), &session{mailbox: "a@example.test", password: goodPW}, readArgs{Folder: "INBOX", UID: 7, Offset: offset})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.(wrapped).v)
	var out struct{ Messages []messageOut }
	if err := json.Unmarshal(b, &out); err != nil || len(out.Messages) != 1 {
		t.Fatalf("result %s: %v", b, err)
	}
	return out.Messages[0]
}

// A body longer than the server reads is marked on every read, and its text ends in a line
// saying so: reading on to the end never makes it look whole.
func TestLongBodyIsMarked(t *testing.T) {
	html := "<p>" + strings.Repeat("word ", (maxSourceBytes+100_000)/5)
	h := bodyHandler(t, html)
	first := readOne(t, h, 0)
	if !first.BodyCut || !first.Truncated || utf8.RuneCountInString(first.Body) != bodyLimit {
		t.Errorf("first read: cut %v, truncated %v, %d characters", first.BodyCut, first.Truncated, len(first.Body))
	}
	text, _ := bodyText(html[:maxSourceBytes], true)
	whole := redact(text) + "\n" + msgBodyCut
	last := readOne(t, h, utf8.RuneCountInString(whole)-100)
	if !last.BodyCut || last.Truncated || !strings.HasSuffix(last.Body, "\n"+msgBodyCut) {
		t.Errorf("last read: cut %v, truncated %v, ends %q", last.BodyCut, last.Truncated, last.Body[max(0, len(last.Body)-60):])
	}

	short := readOne(t, bodyHandler(t, "<p>Short news</p>"), 0)
	if short.BodyCut || short.Truncated || short.Body != "Short news" {
		t.Errorf("short body: %+v", short)
	}
}

// At most maxConversions bodies are turned into text at once, and a call waiting for its turn
// gives up when its context ends.
func TestConversionsAreBounded(t *testing.T) {
	var mu sync.Mutex
	running, most := 0, 0
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 * maxConversions {
		wg.Go(func() {
			convert(t.Context(), func() {
				mu.Lock()
				running++
				most = max(most, running)
				mu.Unlock()
				<-release
				mu.Lock()
				running--
				mu.Unlock()
			})
		})
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := convert(ctx, func() { t.Error("ran past the bound") }); err == nil {
		t.Error("a waiting call did not give up with its context")
	}
	close(release)
	wg.Wait()
	if most != maxConversions {
		t.Errorf("%d ran at once, want %d", most, maxConversions)
	}
}

// A log entry cuts a sender's Message-ID as a result would.
func TestMessageIDCut(t *testing.T) {
	h := scriptedHandler(t, "<p>x", strings.Repeat("i", 1000)+"@example.test")
	var msgs []pbmail.Message
	err := h.pool.Do(t.Context(), (&session{mailbox: "a@example.test", password: goodPW}).account(), func(c *pbmail.Conn) (err error) {
		msgs, err = c.Messages("INBOX", []imap.UID{7})
		return err
	})
	if err != nil || len(msgs) != 1 || len(msgs[0].MessageID()) < 1000 {
		t.Fatalf("messages %v, %v", msgs, err)
	}
	var e entry
	e.describe(msgs[0])
	if utf8.RuneCountInString(e.MessageID) != maxMessageID+utf8.RuneCountInString(cutMark) || !strings.HasSuffix(e.MessageID, cutMark) {
		t.Errorf("message id: %d characters", utf8.RuneCountInString(e.MessageID))
	}
}

// A body the parser refuses (nested over 512 deep), one past compose's work budget, and one
// whose transfer encoding breaks are each marked as cut, with their own last line.
func TestUnreadBodiesAreMarked(t *testing.T) {
	// A message whose structure the server refuses has that line for its body.
	if o := readOne(t, bodyHandler(t, refusedMessage), 0); !o.BodyCut || o.Body != msgUnreadable {
		t.Errorf("refused: cut %v, body %q", o.BodyCut, o.Body)
	}
	deep := readOne(t, bodyHandler(t, "<p>start</p>"+strings.Repeat("<div>", 600)+"lost"), 0)
	if !deep.BodyCut || deep.Body != msgBodyComplex {
		t.Errorf("deep: cut %v, body %q", deep.BodyCut, deep.Body)
	}
	var b strings.Builder
	b.WriteString("<p>start")
	for i := range 400 {
		fmt.Fprintf(&b, "<font color=%d>", i)
	}
	b.WriteString(strings.Repeat("</p><p>x", 20_000))
	complex := readOne(t, bodyHandler(t, b.String()), 0)
	if !complex.BodyCut || !strings.HasPrefix(complex.Body, "start") {
		t.Errorf("complex: cut %v, body %q…", complex.BodyCut, complex.Body[:min(40, len(complex.Body))])
	}
	if got := bodyEnd(pbmail.Source{Damaged: true}, false); got != msgBodyDamaged {
		t.Errorf("damaged: %q", got)
	}
	if got := bodyEnd(pbmail.Source{Damaged: true, Truncated: true}, true); got != msgBodyComplex {
		t.Errorf("all three: %q", got)
	}
	if got := bodyEnd(pbmail.Source{}, false); got != "" {
		t.Errorf("whole: %q", got)
	}
}

// A reply to a message whose header is too long to read whole is refused, rather than built from
// part of the header.
func TestReplyLongHeader(t *testing.T) {
	probe := regexp.MustCompile(`BODY\.PEEK\[HEADER\]<(\d+)\.1>`)
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case verb != "UID":
			return tag + " OK\r\n", false
		case strings.Contains(line, "HEADER.FIELDS"):
			t.Errorf("asked for header fields: %s", line)
		case probe.MatchString(line):
			var b strings.Builder
			b.WriteString(`* 1 FETCH (UID 7 FLAGS () INTERNALDATE "16-Dec-2026 10:00:00 +0000"`)
			for _, m := range probe.FindAllStringSubmatch(line, -1) {
				fmt.Fprintf(&b, " BODY[HEADER]<%s> {1}\r\nx", m[1])
			}
			return b.String() + ")\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODYSTRUCTURE"):
			return `* 1 FETCH (UID 7 BODYSTRUCTURE ("text" "plain" ("charset" "utf-8") NIL NIL "7bit" 2 1 NIL NIL NIL NIL))` + "\r\n" + tag + " OK done\r\n", false
		case strings.Contains(line, "BODY.PEEK[TEXT]"):
			return "* 1 FETCH (UID 7 BODY[TEXT]<0> {2}\r\nHi)\r\n" + tag + " OK done\r\n", false
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	server := &pbmail.Server{IMAPAddr: addr, TLS: &tls.Config{InsecureSkipVerify: true}}
	h := NewHandler(t.Context(), Config{Folder: DefaultFolder}, pbmail.NewPairPool(t.Context(), server, clk.Now, "postbox-mcp"), clk)
	s := &session{mailbox: "a@example.test", password: goodPW}
	_, _, err := h.replyDraft(t.Context(), s, replyRef{Folder: "INBOX", UID: 7}, true, compose.Person{Email: "a@example.test"})
	if _, ok := err.(userError); !ok || !strings.Contains(err.Error(), "too long") {
		t.Errorf("got %v", err)
	}
}
