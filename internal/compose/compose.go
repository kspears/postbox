// Package compose turns what the composer holds into a message, and a saved draft back into
// what the composer holds.
package compose

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	nethtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/kspears/postbox/internal/render"
)

// Person is a name and address.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (p Person) address() *gomail.Address { return &gomail.Address{Name: p.Name, Address: p.Email} }

// Attachment is a file carried by the message: a part of a message already on the server (the
// one being forwarded, or the draft itself), or a file the person added.
type Attachment struct {
	Folder string `json:"folder,omitempty"`
	UID    uint32 `json:"uid,omitempty"`
	Part   string `json:"part,omitempty"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	// Data is the file's content, when it came with the request rather than from the server.
	Data []byte `json:"data,omitempty"`
	// Inline marks an image shown in the body, referred to there as cid:<ContentID>.
	Inline    bool   `json:"inline,omitempty"`
	ContentID string `json:"contentId,omitempty"`
}

// Draft is the composer's content.
type Draft struct {
	// UID is the draft's place in the Drafts folder, 0 until it is first saved.
	UID         uint32       `json:"uid,omitempty"`
	From        Person       `json:"from"`
	To          []Person     `json:"to"`
	Cc          []Person     `json:"cc"`
	Bcc         []Person     `json:"bcc"`
	Subject     string       `json:"subject"`
	Text        string       `json:"text"`
	HTML        string       `json:"html,omitempty"`
	MessageID   string       `json:"messageId,omitempty"`
	InReplyTo   string       `json:"inReplyTo,omitempty"`
	References  []string     `json:"references,omitempty"`
	Attachments []Attachment `json:"attachments"`
}

// NewDraft is an empty draft from me, with every list empty rather than nil.
func NewDraft(me Person) *Draft {
	return &Draft{From: me, To: []Person{}, Cc: []Person{}, Bcc: []Person{}, Attachments: []Attachment{}}
}

// Recipients is everyone the message goes to, Bcc included, each address once.
func (d *Draft) Recipients() []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]Person{d.To, d.Cc, d.Bcc} {
		for _, p := range list {
			addr := strings.ToLower(strings.TrimSpace(p.Email))
			if addr != "" && !seen[addr] {
				seen[addr] = true
				out = append(out, p.Email)
			}
		}
	}
	return out
}

// NewMessageID returns a fresh Message-ID (without angle brackets) under the sender's domain.
func NewMessageID(from string) string { return MessageID(strings.ToLower(rand.Text()), from) }

// MessageID is the Message-ID (without angle brackets) made of id and the sender's domain.
func MessageID(id, from string) string {
	domain := "postbox.invalid"
	if _, d, ok := strings.Cut(from, "@"); ok && d != "" {
		domain = d
	}
	return id + "@" + domain
}

// maxParts is the most parts Build writes, the message and its multiparts counted. Dovecot tells
// 10,000 apart and puts everything after them in the last, so a draft with one more could not be
// opened, and saved again would lose files.
const maxParts = 9_999

// ErrTooManyFiles means a draft has more files than fit in maxParts.
var ErrTooManyFiles = errors.New("more files than the mail server can tell apart")

// partsOf is how many parts Build writes for d: the message, its text in two versions side by
// side, the files, and a multipart of the images the body shows. An attached message counts
// twice, for itself and for what is in it.
func partsOf(d *Draft) int {
	n := 4 + len(d.Attachments)
	if slices.ContainsFunc(d.Attachments, shownInBody) {
		n++
	}
	for _, a := range d.Attachments {
		if t, _, _ := mime.ParseMediaType(mediaType(oneLine(a.Type))); strings.HasPrefix(t, "message/") {
			n++
		}
	}
	return n
}

// Build writes d as a message, Bcc header included, as it is kept in Drafts and Sent (the
// outbox removes it from the recipients' copy). data supplies the content of attachments that
// refer to parts on the server. It reports ErrTooManyFiles before it asks for any.
func Build(d *Draft, date time.Time, data func(Attachment) ([]byte, error)) ([]byte, error) {
	if partsOf(d) > maxParts {
		return nil, ErrTooManyFiles
	}
	var h gomail.Header
	h.SetDate(date)
	h.SetAddressList("From", []*gomail.Address{d.From.address()})
	set := func(key string, people []Person) {
		if len(people) == 0 {
			return
		}
		addrs := make([]*gomail.Address, len(people))
		for i, p := range people {
			addrs[i] = p.address()
		}
		h.SetAddressList(key, addrs)
	}
	set("To", d.To)
	set("Cc", d.Cc)
	set("Bcc", d.Bcc)
	h.SetSubject(d.Subject)
	if d.MessageID == "" {
		d.MessageID = NewMessageID(d.From.Email)
	}
	h.SetMessageID(d.MessageID)
	if d.InReplyTo != "" {
		h.SetMsgIDList("In-Reply-To", []string{d.InReplyTo})
	}
	if len(d.References) > 0 {
		h.SetMsgIDList("References", d.References)
	}
	h.Set("MIME-Version", "1.0")
	h.Set("User-Agent", "Postbox")

	// A rich-text message is its HTML, with the text made from it; a plain one is its text,
	// with the HTML made from it.
	body, text := render.Composed(d.HTML), d.Text
	if body == "" {
		body = TextToHTML(d.Text)
	} else {
		text = HTMLToText(body)
	}

	// Header values come from other people's mail; a line break would end the header early.
	var images, files []Attachment
	for _, a := range d.Attachments {
		a.Name, a.Type, a.ContentID = oneLine(a.Name), oneLine(a.Type), oneLine(a.ContentID)
		if shownInBody(a) {
			images = append(images, a)
		} else {
			files = append(files, a)
		}
	}

	// The text and HTML side by side, with the images the HTML shows beside it in a related
	// part, then the files.
	var buf bytes.Buffer
	h.SetContentType("multipart/mixed", nil)
	top, err := message.CreateWriter(&buf, h.Header)
	if err != nil {
		return nil, err
	}
	withBody := top
	if len(images) > 0 {
		if withBody, err = top.CreatePart(partHeader("multipart/related", map[string]string{"type": "multipart/alternative"})); err != nil {
			return nil, err
		}
	}
	alt, err := withBody.CreatePart(partHeader("multipart/alternative", nil))
	if err != nil {
		return nil, err
	}
	if err := writeText(alt, "text/plain", text); err != nil {
		return nil, err
	}
	if err := writeText(alt, "text/html", "<!doctype html><html><body>"+body+"</body></html>"); err != nil {
		return nil, err
	}
	if err := alt.Close(); err != nil {
		return nil, err
	}
	for _, a := range images {
		if err := writeAttachment(withBody, a, data); err != nil {
			return nil, err
		}
	}
	if withBody != top {
		if err := withBody.Close(); err != nil {
			return nil, err
		}
	}
	for _, a := range files {
		if err := writeAttachment(top, a, data); err != nil {
			return nil, err
		}
	}
	if err := top.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Saved is where d's attachments are once Build's message is stored at folder/uid. Build writes
// the body as part 1, then the files as parts 2, 3 and on; images shown in the body sit inside
// part 1, after the text and HTML, as 1.2, 1.3 and on.
func Saved(d *Draft, folder string, uid uint32) []Attachment {
	out := make([]Attachment, len(d.Attachments))
	image, file := 2, 2
	for i, a := range d.Attachments {
		if a.Data != nil {
			a.Size = int64(len(a.Data))
		}
		if shownInBody(a) {
			a.Part = "1." + strconv.Itoa(image)
			image++
		} else {
			a.Part = strconv.Itoa(file)
			file++
		}
		a.Folder, a.UID, a.Data = folder, uid, nil
		out[i] = a
	}
	return out
}

func shownInBody(a Attachment) bool { return a.Inline && a.ContentID != "" }

func partHeader(mediaType string, params map[string]string) message.Header {
	var h message.Header
	h.SetContentType(mediaType, params)
	return h
}

// writeAttachment writes a as a part of w: an image shown in the body (inline, with its
// Content-ID), or a file.
func writeAttachment(w *message.Writer, a Attachment, data func(Attachment) ([]byte, error)) error {
	content := a.Data
	if content == nil {
		var err error
		if content, err = data(a); err != nil {
			return fmt.Errorf("attachment %q: %w", a.Name, err)
		}
	}
	var h message.Header
	h.Set("Content-Type", mediaType(a.Type))
	if t, params, err := h.ContentType(); err == nil {
		params["name"] = a.Name
		h.SetContentType(t, params)
	}
	disposition := "attachment"
	if shownInBody(a) {
		disposition = "inline"
		h.Set("Content-ID", "<"+a.ContentID+">")
	}
	h.SetContentDisposition(disposition, map[string]string{"filename": a.Name})
	h.Set("Content-Transfer-Encoding", "base64")
	pw, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	if _, err := pw.Write(content); err != nil {
		return err
	}
	return pw.Close()
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func oneLine(s string) string { return lineBreaks.Replace(s) }

func writeText(w *message.Writer, mediaType, content string) error {
	h := partHeader(mediaType, map[string]string{"charset": "utf-8"})
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(pw, content); err != nil {
		return err
	}
	return pw.Close()
}

// mediaType is the type an attachment is written with. One of a multipart type, as browsers give
// a saved web page (.mhtml), would be written as parts, without its content.
func mediaType(t string) string {
	if parsed, _, err := mime.ParseMediaType(t); err != nil || strings.HasPrefix(parsed, "multipart/") {
		return "application/octet-stream"
	}
	return t
}

var webAddress = regexp.MustCompile(`https?://[^\s<>"']+[^\s<>"'.,;:!?)\]]`)

// TextToHTML is the HTML version of plain text: escaped, line breaks kept, web addresses linked,
// and quoted lines ("> ") shown as quotes.
func TextToHTML(text string) string {
	var b strings.Builder
	quoting := false
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		quoted := strings.HasPrefix(line, ">")
		if quoted && !quoting {
			b.WriteString(`<blockquote style="margin:0 0 0 .8ex;border-left:1px solid #ccc;padding-left:1ex">`)
		}
		if !quoted && quoting {
			b.WriteString("</blockquote>")
		}
		quoting = quoted
		if quoted {
			line = strings.TrimPrefix(strings.TrimPrefix(line, ">"), " ")
		}
		last := 0
		for _, m := range webAddress.FindAllStringIndex(line, -1) {
			b.WriteString(html.EscapeString(line[last:m[0]]))
			u := html.EscapeString(line[m[0]:m[1]])
			b.WriteString(`<a href="` + u + `">` + u + `</a>`)
			last = m[1]
		}
		b.WriteString(html.EscapeString(line[last:]))
		b.WriteString("<br>")
	}
	if quoting {
		b.WriteString("</blockquote>")
	}
	return b.String()
}

// HTMLToText is a readable plain-text version of an HTML body: one line per paragraph, quoted
// passages marked "> ", list items "- " or "1. ", and a link's address after its text when the
// two differ. A document past the work budget (see budget), or whose text passes textLimit, is
// converted up to where it passes it, and the text ends in a line of TooComplex.
func HTMLToText(doc string) string {
	root, cut, err := parseBudgeted(doc)
	if err != nil {
		return ""
	}
	text, full := treeToText(root, textLimit(doc))
	if cut || full {
		text = strings.TrimRight(text+"\n\n"+TooComplex, "\n")
	}
	return text
}

// textLimit is the most text, in bytes, a document of doc's size is turned into. Text is
// shorter than its HTML but for what the conversion adds: quote markers as deep as
// maxQuoteDepth, list numbers, and the address after a link, which the parser repeats in each
// copy it makes of the link.
func textLimit(doc string) int { return 8*len(doc) + 64<<10 }

// treeToText is HTMLToText for a parsed document, up to limit bytes; full reports that the
// text passed it and was cut there.
func treeToText(root *nethtml.Node, limit int) (text string, full bool) {
	w := textWriter{items: map[*nethtml.Node]int{}, linkIsText: linksShowingAddress(root), limit: limit}
	w.walk(root)
	w.endLine()
	lines := strings.Split(strings.Join(w.lines, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")), w.full
}

var blankRuns = regexp.MustCompile(`\n{3,}`)

// maxQuoteDepth is the most "> " markers a line is written with. Deeper quotes are written at
// this depth, so text nested in hundreds of blockquotes cannot grow many times over.
const maxQuoteDepth = 10

// textWriter collects lines of text, each prefixed by the quote depth it was written at.
type textWriter struct {
	lines  []string
	line   strings.Builder
	quote  int
	open   bool   // the current line has text
	marker string // a list marker, written before the next text
	// items counts the items of each numbered list written so far.
	items map[*nethtml.Node]int
	// linkIsText holds the links whose text is their address, which is then not repeated.
	linkIsText map[*nethtml.Node]bool
	// size is the bytes of the lines written; past limit, full is set and nothing more is.
	size, limit int
	full        bool
}

func (w *textWriter) write(s string) {
	if strings.TrimSpace(s) == "" && !w.open || w.full {
		return
	}
	if w.size+w.line.Len()+len(w.marker)+len(s) > w.limit {
		w.full = true
		return
	}
	w.line.WriteString(w.marker + s)
	w.marker = ""
	w.open = true
}

func (w *textWriter) endLine() {
	prefix := strings.Repeat("> ", min(w.quote, maxQuoteDepth))
	if w.open {
		w.lines = append(w.lines, prefix+strings.TrimSpace(w.line.String()))
	} else if w.line.Len() == 0 && len(w.lines) > 0 && w.lines[len(w.lines)-1] != strings.TrimSpace(prefix) {
		w.lines = append(w.lines, strings.TrimSpace(prefix))
	} else {
		w.line.Reset()
		return
	}
	w.size += len(w.lines[len(w.lines)-1]) + 1
	if w.size > w.limit {
		w.full = true
	}
	w.line.Reset()
	w.open = false
}

var spaces = regexp.MustCompile(`[ \t\r\n]+`)

func (w *textWriter) walk(n *nethtml.Node) {
	if w.full {
		return
	}
	switch n.Type {
	case nethtml.TextNode:
		w.write(spaces.ReplaceAllString(n.Data, " "))
		return
	case nethtml.ElementNode:
		switch n.DataAtom {
		case atom.Script, atom.Style, atom.Head, atom.Title:
			return
		case atom.Br:
			w.flush()
			return
		case atom.Blockquote:
			w.flush()
			w.quote++
			w.children(n)
			w.flush()
			w.quote--
			return
		case atom.Li:
			w.flush()
			marker := "- "
			if n.Parent != nil && n.Parent.DataAtom == atom.Ol {
				// Items are walked in order, so the count so far numbers this one.
				w.items[n.Parent]++
				marker = strconv.Itoa(w.items[n.Parent]) + ". "
			}
			w.marker = marker
			w.children(n)
			w.marker = ""
			w.flush()
			return
		case atom.A:
			w.children(n)
			if href := attr(n, "href"); href != "" && !strings.HasPrefix(href, "mailto:") && !w.linkIsText[n] {
				w.write(" <" + href + ">")
			}
			return
		case atom.P:
			// One paragraph is one line, as the composer makes one per press of Enter; an empty
			// one is a blank line.
			w.flush()
			w.children(n)
			w.endLine()
			return
		case atom.Div, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Pre, atom.Tr, atom.Ul, atom.Ol, atom.Hr:
			w.flush()
			w.children(n)
			w.flush()
			return
		}
	}
	w.children(n)
}

// flush ends the current line if it has text.
func (w *textWriter) flush() {
	if w.open {
		w.endLine()
	}
}

func (w *textWriter) children(n *nethtml.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.walk(c)
	}
}

// linksShowingAddress finds the links whose text, spaces collapsed and trimmed, is their
// address. It reads the document once, handing each piece of text to every link it is inside,
// and a link stops taking text once it holds more than its address: links nested through
// tables or objects cannot make the work grow with depth times length.
func linksShowingAddress(root *nethtml.Node) map[*nethtml.Node]bool {
	out := map[*nethtml.Node]bool{}
	var open []*linkText
	var walk func(*nethtml.Node)
	walk = func(n *nethtml.Node) {
		if n.Type == nethtml.TextNode && len(open) > 0 {
			c := newChunk(n.Data)
			for _, l := range open {
				l.add(c)
			}
		}
		var l *linkText
		if n.Type == nethtml.ElementNode && n.DataAtom == atom.A {
			if href := attr(n, "href"); href != "" && !strings.HasPrefix(href, "mailto:") {
				l = &linkText{href: href}
				open = append(open, l)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if l != nil {
			open = open[:len(open)-1]
			out[n] = !l.over && l.text.String() == l.href
		}
	}
	walk(root)
	return out
}

// chunk is one text node with its spaces collapsed, and where it starts and ends once
// trimmed of white space.
type chunk struct {
	s          string
	start, end int // s[start:end] is s trimmed; start == len(s) when s is all white space
}

func newChunk(data string) chunk {
	s := spaces.ReplaceAllString(data, " ")
	notSpace := func(r rune) bool { return !unicode.IsSpace(r) }
	c := chunk{s: s, start: len(s)}
	if i := strings.LastIndexFunc(s, notSpace); i >= 0 {
		_, size := utf8.DecodeRuneInString(s[i:])
		c.start, c.end = strings.IndexFunc(s, notSpace), i+size
	}
	return c
}

// linkText gathers a link's text as strings.TrimSpace of its collapsed text would give it,
// no further than its address's length.
type linkText struct {
	href    string
	text    strings.Builder // from the first character that is not white space to the last so far
	pending strings.Builder // the white space after text, written once more text follows
	long    bool            // pending is longer than href
	over    bool            // the text is longer than href, so it is not href
}

func (l *linkText) add(c chunk) {
	if l.over {
		return
	}
	s := c.s
	if l.text.Len() == 0 {
		s = s[c.start:] // leading white space is trimmed
	} else if !l.long && strings.HasSuffix(l.pending.String(), " ") && strings.HasPrefix(s, " ") {
		s = s[1:] // runs of spaces across text nodes collapse to one
	}
	if c.start == len(c.s) { // all white space
		if l.text.Len() > 0 {
			l.addPending(s)
		}
		return
	}
	core := s[:len(s)-(len(c.s)-c.end)]
	if l.long || l.text.Len()+l.pending.Len()+len(core) > len(l.href) {
		l.over = true
		return
	}
	l.text.WriteString(l.pending.String())
	l.text.WriteString(core)
	l.pending.Reset()
	l.long = false
	l.addPending(c.s[c.end:])
}

func (l *linkText) addPending(s string) {
	if l.long || l.pending.Len()+len(s) > len(l.href) {
		l.long = true
		return
	}
	l.pending.WriteString(s)
}

func attr(n *nethtml.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// Address formats a person for reading, as in a quote header: Name <address>.
func Address(p Person) string {
	if p.Name == "" {
		return p.Email
	}
	return p.Name + " <" + p.Email + ">"
}
