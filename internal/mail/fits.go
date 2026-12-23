package mail

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// ErrUnclear means a message is not put together the way the server's structure of it says, so a
// copy made from the parts the server lists could lose a file or hold one cut short.
var ErrUnclear = errors.New("the message's parts cannot be told apart with certainty")

// fits reads a whole message from r and reports ErrUnclear unless it is exactly the parts of bs,
// the server's structure of it, one after the other, with nothing between them that could be
// another: each part's header made of header fields alone, its body as long as the server says,
// and then the line that parts it from the next.
//
// Mail readers disagree about malformed mail, and the server lists some of it without a file that
// is there, or with one emptied. So this does not look for what readers disagree about; it
// accepts only mail that leaves them nothing to disagree about.
func fits(r io.Reader, bs imap.BodyStructure) error {
	f := &fitter{lines: lineReader{r: bufio.NewReaderSize(r, 32<<10)}, body: bufio.NewReaderSize(nil, 32<<10)}
	if !f.header(bs, true) || !f.part(bs) {
		return cmp.Or(f.lines.err, ErrUnclear)
	}
	if _, ok := f.lines.next(); ok {
		return ErrUnclear
	}
	return f.lines.err
}

type fitter struct {
	lines lineReader
	body  *bufio.Reader
	// open holds "--" and the boundary of each multipart being read, the innermost last.
	open []string
}

// part reads the body of one part of the structure, a multipart up to and with the line after it.
func (f *fitter) part(bs imap.BodyStructure) bool {
	switch p := bs.(type) {
	case *imap.BodyStructureSinglePart:
		return f.single(int64(p.Size))
	case *imap.BodyStructureMultiPart:
		return f.multi(p)
	}
	return false
}

// single reads a body of size bytes. No line of it may start as one that parts an open multipart.
func (f *fitter) single(size int64) bool {
	limited := &io.LimitedReader{R: f.lines.r, N: size}
	f.body.Reset(limited)
	in := lineReader{r: f.body}
	for {
		line, ok := in.next()
		if !ok {
			break
		}
		if f.parting(line.text) {
			return false
		}
	}
	f.lines.err = in.err
	return in.err == nil && limited.N == 0
}

// multi reads a multipart: what comes before its first part, its parts, and what comes after.
func (f *fitter) multi(p *imap.BodyStructureMultiPart) bool {
	if p.Extended == nil || p.Extended.Params["boundary"] == "" {
		return false
	}
	own := "--" + p.Extended.Params["boundary"]
	parent := ""
	if len(f.open) > 0 {
		parent = f.open[len(f.open)-1]
	}
	f.open = append(f.open, own)
	defer func() { f.open = f.open[:len(f.open)-1] }()

	for {
		line, ok := f.lines.next()
		if !ok {
			return false
		}
		if line.is(own) {
			break
		}
		if !f.between(line) {
			return false
		}
	}
	for i, child := range p.Children {
		if !f.header(child, false) || !f.part(child) {
			return false
		}
		if _, single := child.(*imap.BodyStructureSinglePart); single && !f.lines.lineEnd() {
			return false
		}
		last, want := i == len(p.Children)-1, own
		if last {
			want += "--"
		}
		line, ok := f.lines.next()
		if !ok {
			return last && f.lines.err == nil // the message may end without the last line, as one cut short does
		}
		if !line.is(want) {
			return false
		}
	}
	for {
		line, ok := f.lines.next()
		if !ok {
			return f.lines.err == nil
		}
		if parent != "" && (line.is(parent) || line.is(parent+"--")) {
			f.lines.unread(line)
			return true
		}
		if !line.is(own+"--") && !f.between(line) {
			return false
		}
	}
}

// between reports whether a line outside every part is text no reader takes for part of one. A
// file needs a line that parts it from what is before, then a Content- field.
func (f *fitter) between(line line) bool {
	return !f.parting(line.text) && !contentField.Match(line.text)
}

// parting reports whether text starts as a line that parts an open multipart: Dovecot takes it
// for one, whatever follows on the line.
func (f *fitter) parting(text []byte) bool {
	if !bytes.HasPrefix(text, []byte("--")) {
		return false
	}
	for _, b := range f.open {
		if bytes.HasPrefix(text, []byte(b)) {
			return true
		}
	}
	return false
}

var (
	headerField  = regexp.MustCompile(`^[!-9;-~]+[ \t]*:`)
	contentField = regexp.MustCompile(`(?i)^content-[!-9;-~]*[ \t]*:`)
	boundaryIs   = regexp.MustCompile(`(?i)boundary[ \t]*[*0-9]*[ \t]*=`)
)

// holdsContentField reports whether a line of text starts as a Content- field.
func holdsContentField(text []byte) bool {
	lines := lineReader{r: bufio.NewReader(bytes.NewReader(text))}
	for {
		line, ok := lines.next()
		if !ok || contentField.Match(line.text) {
			return ok
		}
	}
}

// maxContentFields is the most Content- fields the header of a part may have.
const maxContentFields = 32

// maxContentType is the longest Content-Type of a multipart that is read.
const maxContentType = 8 << 10

// header reads the header of the message or of a part, with the empty line after it. Each line
// must be a field or the rest of one: with the empty line missing, the server takes the body for
// more header and gives it to no one. A Content- field given twice, or a multipart's boundary
// given twice, could be read either way.
func (f *fitter) header(bs imap.BodyStructure, top bool) bool {
	_, multi := bs.(*imap.BodyStructureMultiPart)
	seen := map[string]bool{}
	var contentType []byte
	inType := false
	for first := true; ; first = false {
		line, ok := f.lines.next()
		if !ok {
			// A message may be a header alone.
			return top && !multi && f.lines.err == nil
		}
		if line.bareCR {
			return false
		}
		switch {
		case len(line.text) == 0:
			return !multi || len(contentType) <= maxContentType && len(boundaryIs.FindAllIndex(contentType, 2)) == 1
		case line.text[0] == ' ' || line.text[0] == '\t':
			if first {
				return false
			}
		case top && first && (bytes.HasPrefix(line.text, []byte("From ")) || bytes.HasPrefix(line.text, []byte(">From "))):
			// The line mbox files put before a message.
			inType = false
		case !headerField.Match(line.text):
			return false
		default:
			name, _, _ := bytes.Cut(line.text, []byte(":"))
			key := strings.ToLower(string(name))
			inType = key == "content-type"
			if strings.HasPrefix(key, "content-") {
				// With a space before the colon, some readers end the header there.
				if seen[key] || len(seen) == maxContentFields || strings.ContainsAny(key, " \t") {
					return false
				}
				seen[key] = true
			}
		}
		if inType && len(contentType) <= maxContentType {
			contentType = append(contentType, line.text...)
		}
	}
}

// line is one line without its end. A long one is given by its start, maxLine bytes.
type line struct {
	text   []byte
	bareCR bool // it ends in a carriage return alone, which some readers take for a line end
}

const maxLine = 8 << 10

// is reports whether the line is s, white space after it aside.
func (l line) is(s string) bool { return string(bytes.TrimRight(l.text, " \t")) == s }

// lineReader reads lines that end in LF, CRLF or a carriage return alone.
type lineReader struct {
	r    *bufio.Reader
	back *line // given back by unread
	buf  []byte
	err  error // why reading stopped, when not at the end
}

func (l *lineReader) unread(ln line) { l.back = &ln }

// next returns the next line, which stays valid until the call after it, or false at the end.
func (l *lineReader) next() (line, bool) {
	if l.back != nil {
		ln := *l.back
		l.back = nil
		return ln, true
	}
	l.buf = l.buf[:0]
	any := false
	for {
		b, err := l.r.Peek(1)
		if len(b) == 0 {
			if err != io.EOF {
				l.err = err
				return line{}, false
			}
			return line{text: l.buf}, any
		}
		any = true
		b, _ = l.r.Peek(l.r.Buffered())
		i := bytes.IndexAny(b, "\r\n")
		n := i
		if i < 0 {
			n = len(b)
		}
		l.buf = append(l.buf, b[:min(n, max(0, maxLine-len(l.buf)))]...)
		if i < 0 {
			l.r.Discard(n)
			continue
		}
		cr := b[i] == '\r'
		l.r.Discard(i + 1)
		if cr {
			b, err := l.r.Peek(1)
			if err != nil && err != io.EOF {
				l.err = err
				return line{}, false
			}
			if len(b) == 1 && b[0] == '\n' {
				l.r.Discard(1)
				cr = false
			}
		}
		return line{text: l.buf, bareCR: cr}, true
	}
}

// lineEnd reads the end of the line a body stopped in, if there is one. It reports false when
// the body stopped in the middle of a line.
func (l *lineReader) lineEnd() bool {
	b, err := l.r.Peek(2)
	if err != nil && err != io.EOF {
		l.err = err
		return false
	}
	switch {
	case len(b) == 0:
	case b[0] == '\n':
		l.r.Discard(1)
	case string(b) == "\r\n":
		l.r.Discard(2)
	default:
		return string(b) == "--" // an empty body, right after its header
	}
	return true
}
