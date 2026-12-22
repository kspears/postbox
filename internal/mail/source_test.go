package mail

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail/mailtest"
)

// sourceServer serves one message: an HTML part holding html, and a 50 MB attachment that must
// never be asked for. It records every FETCH line.
func sourceServer(t *testing.T, html string) (*Pool, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var fetches []string
	partial := regexp.MustCompile(`BODY\.PEEK\[1\]<0\.(\d+)>`)
	fields := regexp.MustCompile(`BODY\.PEEK\[HEADER\.FIELDS \(([^)]*)\)\](<0\.\d+>)?`)
	const header = "From: Alice <alice@example.test>\r\nSubject: Lunch\r\nMessage-ID: <orig@example.test>\r\n\r\n"
	addr := mailtest.Listen(t, "* OK ready\r\n", func(tag, verb, line string) (string, bool) {
		switch {
		case verb == "LOGOUT":
			return "* BYE\r\n" + tag + " OK\r\n", true
		case verb == "SELECT":
			return "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n" + tag + " OK [READ-WRITE] done\r\n", false
		case verb == "UID" && strings.Contains(line, "BODYSTRUCTURE"):
			return fmt.Sprintf(`* 1 FETCH (UID 7 BODYSTRUCTURE (("text" "html" ("charset" "utf-8") NIL NIL "8bit" %d 1 NIL NIL NIL NIL)`+
				`("application" "pdf" ("name" "big.pdf") NIL NIL "base64" 52428800 NIL ("attachment" ("filename" "big.pdf")) NIL NIL) "mixed" ("boundary" "b") NIL NIL NIL))`+"\r\n"+
				tag+" OK done\r\n", len(html)), false
		case verb == "UID" && strings.Contains(line, "FETCH"):
			mu.Lock()
			fetches = append(fetches, line)
			mu.Unlock()
			var b strings.Builder
			b.WriteString("* 1 FETCH (UID 7")
			if m := fields.FindStringSubmatch(line); m != nil {
				origin := ""
				if m[2] != "" {
					origin = "<0>"
				}
				fmt.Fprintf(&b, " BODY[HEADER.FIELDS (%s)]%s {%d}\r\n%s", m[1], origin, len(header), header)
			}
			if m := partial.FindStringSubmatch(line); m != nil {
				var n int
				fmt.Sscan(m[1], &n)
				body := html[:min(n, len(html))]
				fmt.Fprintf(&b, " BODY[1]<0> {%d}\r\n%s", len(body), body)
			}
			b.WriteString(")\r\n" + tag + " OK done\r\n")
			return b.String(), false
		}
		return tag + " OK\r\n", false
	})
	clk := &clock.Clock{}
	return NewPool(t.Context(), testServer(addr), clk.Now), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return fetches
	}
}

// BodySource reads the header fields asked for and the body part, up to its limit, and never
// the attachment: replying to mail with a large attachment reads no more than the text.
func TestBodySource(t *testing.T) {
	html := "<p>" + strings.Repeat("é", 100) + "</p>"
	p, fetches := sourceServer(t, html)
	var src Source
	err := p.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		src, err = c.BodySource("INBOX", 7, 1000, "From", "Subject", "Message-ID")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if src.Text != html || !src.HTML || src.Truncated || !strings.Contains(string(src.Header), "Message-ID: <orig@example.test>") {
		t.Errorf("source: %+v", src)
	}
	for _, f := range fetches() {
		if strings.Contains(f, "BODY.PEEK[]") || strings.Contains(f, "BODY.PEEK[2") || strings.Contains(f, "BODY.PEEK[TEXT]") {
			t.Errorf("fetched more than the text: %s", f)
		}
	}

	// Cut inside a two-byte character: the text ends before it and says it was cut.
	err = p.Do(context.Background(), acct("pw"), func(c *Conn) (err error) {
		src, err = c.BodySource("INBOX", 7, 8)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if src.Text != "<p>éé" || !src.Truncated || src.Header != nil {
		t.Errorf("cut source: %q truncated %v header %q", src.Text, src.Truncated, src.Header)
	}
}

// A transfer encoding that breaks part-way is reported, so the text is not passed off as the
// whole part; webmail's decodeBody shows what came before, as it always has.
func TestDecodeTextDamaged(t *testing.T) {
	for _, c := range []struct {
		encoding, raw, text string
		damaged             bool
	}{
		{"base64", "aGVsbG8gd29ybGQh\r\n", "hello world!", false},
		{"base64", "aGVsbG8gd29ybGQh\r\n!!!!bW9yZQ==", "hello world!", true},
		{"quoted-printable", "caf=C3=A9 ok", "café ok", false},
		{"quoted-printable", "caf=C3=A9 \x01 lost", "café ", true},
	} {
		part := &imap.BodyStructureSinglePart{Type: "text", Subtype: "plain", Encoding: c.encoding}
		text, damaged := decodeText([]byte(c.raw), part)
		if text != c.text || damaged != c.damaged {
			t.Errorf("%s %q: %q damaged %v", c.encoding, c.raw, text, damaged)
		}
		if got := decodeBody([]byte(c.raw), part); got != text {
			t.Errorf("decodeBody %q, decodeText %q", got, text)
		}
	}
}
