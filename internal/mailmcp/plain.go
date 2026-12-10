package mailmcp

import (
	"bytes"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"

	"github.com/kspears/postbox/internal/compose"
)

// plainMessage builds one of the server's own messages: one plain-text part, quoted-printable
// so that long lines and any character survive, from and to the mailbox itself.
func plainMessage(mailbox, fromName, subject, body string, date time.Time) []byte {
	var b bytes.Buffer
	from := (&mail.Address{Name: fromName, Address: mailbox}).String()
	fmt.Fprintf(&b, "Date: %s\r\n", date.UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", (&mail.Address{Address: mailbox}).String())
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Message-ID: <%s>\r\n", compose.NewMessageID(mailbox))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
	w := quotedprintable.NewWriter(&b)
	w.Write([]byte(strings.ReplaceAll(body, "\n", "\r\n")))
	w.Close()
	return b.Bytes()
}

// plainText decodes the body text of one of the server's own messages.
func plainText(raw []byte) string {
	var b bytes.Buffer
	b.ReadFrom(quotedprintable.NewReader(bytes.NewReader(raw)))
	return strings.ReplaceAll(b.String(), "\r\n", "\n")
}
