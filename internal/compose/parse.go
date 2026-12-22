package compose

import (
	"bufio"
	"bytes"
	"io"
	"mime"
	"regexp"
	"slices"
	"strconv"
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
	// Attachments are the parts a forward carries, by part number.
	Attachments []Attachment
}

// Parse reads a message as reply, forward and an opened draft need it. folder and uid say where it
// is, so its attachments can refer to their parts there.
func Parse(raw []byte, folder string, uid uint32) (*Original, error) {
	entity, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
		return nil, err
	}
	o := fromHeader(gomail.Header{Header: entity.Header})
	var seen boundaries
	deep := false
	err = walk(entity, func(path []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
			return nil // a broken part is skipped, not fatal
		}
		mediaType, params, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		cut := false
		if strings.HasPrefix(mediaType, "multipart/") {
			seen.add(part.Header, params["boundary"])
			cut = len(path) == maxNesting-1
		}
		if cut {
			deep = true
			mediaType = "application/octet-stream" // as Dovecot has it: one part, not taken apart
		}
		if strings.HasPrefix(mediaType, "multipart/") {
			return nil
		}
		if mediaType == "" {
			mediaType = "text/plain"
		}
		disposition, dparams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		name := dparams["filename"]
		if name == "" {
			name = params["name"]
		}
		attached := disposition == "attachment" || (name != "" && !strings.HasPrefix(mediaType, "text/"))
		body, _ := io.ReadAll(io.LimitReader(part.Body, 8<<20))
		if strings.HasPrefix(mediaType, "text/") {
			body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
		}
		switch {
		case !attached && mediaType == "text/plain" && o.Text == "":
			o.Text = string(body)
		case !attached && mediaType == "text/html" && o.HTML == "":
			o.HTML = string(body)
		case mediaType == "message/rfc822" || attached || len(path) > 0:
			if name == "" {
				name = "attachment"
			}
			a := Attachment{Folder: folder, UID: uid, Part: partName(path), Name: name, Type: mediaType, Size: int64(len(body))}
			if id := strings.Trim(part.Header.Get("Content-ID"), "<> "); id != "" && disposition != "attachment" && !cut {
				a.Inline, a.ContentID = true, id
			}
			o.Attachments = append(o.Attachments, a)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if deep && !seen.plain(raw) {
		for i := range o.Attachments {
			o.Attachments[i].Part = ""
		}
	}
	if o.Text == "" && o.HTML != "" {
		o.Text = HTMLToText(o.HTML)
	}
	return o, nil
}

// maxNesting is how many multipart levels Dovecot takes apart, the message's own included (its
// default limit on nested MIME parts). To Dovecot the multipart at the last level is one part
// of type application/octet-stream holding all that is inside it, and the parts in there have
// no part number: the reading pane lists that one part, and it is what a forward or a draft
// saved again fetches. Parse reads the message the same way, so they carry everything the
// message holds. That also bounds its work: go-message reads every byte through one reader per
// level, so 16,000 levels took 42 seconds.
const maxNesting = 100

// boundaries are those of a message's multiparts. In a message with a part at the last level,
// Parse asks whether Dovecot splits it at the same lines, for the parts to hold what Parse read
// under the same numbers. If that is not certain, its attachments get no part number, and a draft
// that has one of them is not saved or sent: the copy could lose a file, or hold another in its
// place, and would replace the one that has it. Before Parse stopped at the last level, no
// message with an attachment below it could be saved or sent either.
type boundaries struct {
	all map[string]bool
	odd bool // a multipart that programs can read in more than one way
}

// maxBoundary is the longest boundary RFC 2046 allows, and maxBoundaries how many a message can
// have before it counts as odd.
const (
	maxBoundary   = 70
	maxBoundaries = 100_000
)

var (
	plainBoundary = regexp.MustCompile(`^[0-9A-Za-z'()+_,./:=?-]+$`)
	boundaryParam = regexp.MustCompile(`(?i)boundary(\*?)[^=\s"]*\s*=\s*"?([^\s";]*)`)
)

// add adds the boundary of a multipart with header h. Two multiparts with one boundary, a header
// written twice and an encoded multipart, which is not allowed, are odd.
func (s *boundaries) add(h message.Header, boundary string) {
	if s.all == nil {
		s.all = map[string]bool{}
	}
	encoding := strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding")))
	s.odd = s.odd || s.all[boundary] || len(boundary) > maxBoundary || !plainBoundary.MatchString(boundary) ||
		len(h.Values("Content-Type")) != 1 || len(h.Values("Content-Transfer-Encoding")) > 1 ||
		!slices.Contains([]string{"", "7bit", "8bit", "binary"}, encoding)
	s.all[boundary] = true
}

// plain reports whether every line of raw that starts with a boundary is that boundary's
// delimiter and no other's. Dovecot takes any line that starts with one for its delimiter, and
// go-message only one that holds nothing else. Dovecot also splits an attached message, which
// Parse does not, so anything in raw written as a boundary counts as one.
func (s *boundaries) plain(raw []byte) bool {
	for line := range bytes.Lines(raw) {
		if m := boundaryParam.FindSubmatch(line); m != nil {
			s.odd = s.odd || len(m[1]) > 0 // written in pieces or encoded (RFC 2231)
			s.all[string(m[2])] = true
		}
		if s.odd || len(s.all) > maxBoundaries {
			return false
		}
	}
	for line := range bytes.Lines(raw) {
		line, ok := bytes.CutPrefix(line, []byte("--"))
		if !ok {
			continue
		}
		line = bytes.TrimRight(line, " \t\r\n")
		found := 0
		for n := 1; n <= min(len(line), maxBoundary); n++ {
			if !s.all[string(line[:n])] {
				continue
			}
			found++
			if rest := string(line[n:]); found > 1 || rest != "" && rest != "--" {
				return false
			}
		}
	}
	return true
}

// walk is message.Entity.Walk, but for the multipart at the last of maxNesting levels, which
// fn is given as one part, without the parts inside it.
func walk(e *message.Entity, fn message.WalkFunc) error {
	var readers []message.MultipartReader
	var path []int
	part := e
	for {
		var err error
		if part == nil {
			if len(readers) == 0 {
				return nil
			}
			part, err = readers[len(readers)-1].NextPart()
			if err == io.EOF {
				readers, path = readers[:len(readers)-1], path[:len(path)-1]
				continue
			}
			if err != nil && !message.IsUnknownEncoding(err) && !message.IsUnknownCharset(err) {
				return err
			}
			path[len(path)-1]++
		}
		if err := fn(slices.Clone(path), part, err); err != nil {
			return err
		}
		if len(path) < maxNesting-1 {
			if mr := part.MultipartReader(); mr != nil {
				readers, path = append(readers, mr), append(path, -1)
			}
		}
		part = nil
	}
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

// partName is the IMAP part number for a go-message walk path, which counts from 0 where IMAP
// counts from 1; a message that is not multipart is part 1.
func partName(path []int) string {
	if len(path) == 0 {
		return "1"
	}
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n + 1)
	}
	return strings.Join(parts, ".")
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
func FromDraft(raw []byte, folder string, uid uint32) (*Draft, error) {
	o, err := Parse(raw, folder, uid)
	if err != nil {
		return nil, err
	}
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
	return d, nil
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
