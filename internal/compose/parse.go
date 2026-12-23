package compose

import (
	"bufio"
	"bytes"
	"regexp"
	"strings"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/kspears/postbox/internal/render"
)

// Original is a received message as reply and forward need it.
type Original struct {
	From, ReplyTo, To, Cc, Bcc []Person
	Subject                    string
	Date                       string
	MessageID                  string
	InReplyTo                  string
	References                 []string
	Text                       string // the readable text, from the plain part or the HTML one
	HTML                       string
	Attachments                []Attachment // what a forward carries
}

// Read puts together an original from its parts as the mail server gives them.
func Read(header []byte, text, html string, attachments []Attachment) (*Original, error) {
	o, err := ParseHeader(header)
	if err != nil {
		// A line that is no field, as mbox files put before a message, is left out.
		if o, err = ParseHeader(fieldsOnly(header)); err != nil {
			return nil, err
		}
	}
	o.Text, o.HTML, o.Attachments = text, html, attachments
	if o.Text == "" && o.HTML != "" {
		o.Text = HTMLToText(o.HTML)
	}
	return o, nil
}

var headerField = regexp.MustCompile(`^[!-9;-~]+:`)

// fieldsOnly is header without the lines that are neither a field nor the rest of one.
func fieldsOnly(header []byte) []byte {
	var out []byte
	kept := false
	for line := range bytes.Lines(header) {
		if line[0] != ' ' && line[0] != '\t' {
			kept = headerField.Match(line)
		}
		if kept {
			out = append(out, line...)
		}
	}
	return append(out, "\r\n"...)
}

// ParseHeader reads a message's header alone, as a reply needs it: everything Parse gives but
// the text and attachments.
func ParseHeader(header []byte) (*Original, error) {
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(header)))
	if err != nil {
		return nil, err
	}
	return fromHeader(gomail.Header{Header: message.Header{Header: h}}), nil
}

func fromHeader(h gomail.Header) *Original {
	o := &Original{
		From:    people(h, "From"),
		ReplyTo: people(h, "Reply-To"),
		To:      people(h, "To"),
		Cc:      people(h, "Cc"),
		Bcc:     people(h, "Bcc"),
	}
	o.Subject, _ = h.Subject()
	o.Date = h.Get("Date")
	o.MessageID, _ = h.MessageID()
	if ids, _ := h.MsgIDList("In-Reply-To"); len(ids) > 0 {
		o.InReplyTo = ids[0]
	}
	o.References, _ = h.MsgIDList("References")
	if len(o.References) == 0 && o.InReplyTo != "" {
		o.References = []string{o.InReplyTo}
	}
	return o
}

func people(h gomail.Header, key string) []Person {
	addrs, err := h.AddressList(key)
	if err != nil {
		return []Person{}
	}
	out := make([]Person, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, Person{Name: a.Name, Email: a.Address})
	}
	return out
}

// FromDraft turns a saved draft back into the composer's content. A draft written as plain text
// comes back without HTML (its HTML part was made from the text); one written as rich text, or
// in another mail app, keeps its HTML body for the rich-text editor.
func FromDraft(o *Original, uid uint32) *Draft {
	d := NewDraft(Person{})
	d.UID, d.To, d.Cc, d.Bcc, d.Subject, d.Text = uid, o.To, o.Cc, o.Bcc, o.Subject, o.Text
	d.MessageID, d.InReplyTo, d.References = o.MessageID, o.InReplyTo, o.References
	d.Attachments = append(d.Attachments, o.Attachments...)
	if len(o.From) > 0 {
		d.From = o.From[0]
	}
	if body := innerBody(o.HTML); body != "" && body != TextToHTML(o.Text) {
		d.HTML = render.Composed(body)
	}
	return d
}

// innerBody is what is between <body> and </body>, or the whole when there is no body element.
func innerBody(doc string) string {
	lower := strings.ToLower(doc)
	start := strings.Index(lower, "<body")
	if start >= 0 {
		if end := strings.Index(lower[start:], ">"); end >= 0 {
			start += end + 1
		}
	}
	end := strings.LastIndex(lower, "</body>")
	if start < 0 || end < start {
		return doc
	}
	return doc[start:end]
}
