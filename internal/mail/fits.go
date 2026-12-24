package mail

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"mime"
	"regexp"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/charset"
)

// ErrUnclear means a message is not put together the way the server's structure of it says, so a
// copy made from the parts the server lists could lose a file or hold one cut short.
var ErrUnclear = errors.New("the message's parts cannot be told apart with certainty")

// fits reports ErrUnclear unless message is exactly the parts of bs, the server's structure of
// it, one after the other, with nothing between them that could be another: each part's header
// made of header fields alone and saying what the server lists, its body as long as the server
// says, and then the line that parts it from the next. A body must also decode to its end, except
// those of texts. It returns the file names the parts' headers give.
//
// Mail readers disagree about malformed mail, and the server lists some of it without a file that
// is there, or with one emptied. So this does not look for what readers disagree about; it
// accepts only mail that leaves them nothing to disagree about.
func fits(message []byte, bs imap.BodyStructure, texts ...*imap.BodyStructureSinglePart) (map[*imap.BodyStructureSinglePart]string, error) {
	f := &fitter{texts: texts, lines: lineReader{data: message}, names: map[*imap.BodyStructureSinglePart]string{}}
	if !f.header(bs, true) || !f.part(bs) || len(f.lines.data) > 0 {
		return nil, ErrUnclear
	}
	return f.names, nil
}

type fitter struct {
	lines lineReader
	// open holds "--" and the boundary of each multipart being read, the innermost last.
	open  []string
	texts []*imap.BodyStructureSinglePart
	names map[*imap.BodyStructureSinglePart]string
}

// part reads the body of one part of the structure, a multipart up to and with the line after it.
func (f *fitter) part(bs imap.BodyStructure) bool {
	switch p := bs.(type) {
	case *imap.BodyStructureSinglePart:
		return f.single(p)
	case *imap.BodyStructureMultiPart:
		return f.multi(p)
	}
	return false
}

// asIs are the encodings that leave a body as it is.
var asIs = []string{"", "7bit", "8bit", "binary"}

// single reads the body of a part. No line of it may start as one that parts an open multipart.
func (f *fitter) single(p *imap.BodyStructureSinglePart) bool {
	if int64(p.Size) > int64(len(f.lines.data)) {
		return false
	}
	body := f.lines.data[:p.Size]
	f.lines.data = f.lines.data[p.Size:]
	if f.parting(body) {
		return false
	}
	for _, start := range []string{"\n--", "\r--"} {
		for rest := body; ; {
			i := bytes.Index(rest, []byte(start))
			if i < 0 {
				break
			}
			if rest = rest[i+1:]; f.parting(rest) {
				return false
			}
		}
	}
	if slices.Contains(f.texts, p) {
		return true
	}
	if !encoded(p.Encoding) {
		return slices.Contains(asIs, strings.ToLower(p.Encoding)) // any other would be carried as it is, and unreadable
	}
	_, err := io.Copy(io.Discard, decoder(bytes.NewReader(body), p.Encoding))
	return err == nil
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
			return last // the message may end without the last line, as one cut short does
		}
		if !line.is(want) {
			return false
		}
	}
	for {
		before := f.lines
		line, ok := f.lines.next()
		if !ok {
			return true
		}
		if parent != "" && (line.is(parent) || line.is(parent+"--")) {
			f.lines = before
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
	mediaTypeIs  = regexp.MustCompile(`^[^\s/;()"]+/[^\s/;()"]+`)
	quotedIs     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|\([^()]*\)`) // or a comment
	boundaryIs   = regexp.MustCompile(`(?i)(?:^|[;\s])boundary[ \t]*(?:\*([0-9]*)\*?)?[ \t]*=`)
)

// holdsContentField reports whether a line of text starts as a Content- field.
func holdsContentField(text []byte) bool {
	lines := lineReader{data: text}
	for {
		line, ok := lines.next()
		if !ok || contentField.Match(line.text) {
			return ok
		}
	}
}

// partFields are the fields that say what a part is.
var partFields = []string{"content-type", "content-disposition", "content-transfer-encoding"}

const (
	// maxHeader is the longest header of a part that is read. Dovecot leaves out the fields after
	// the first 10 MB of one, and after 50 MB of all headers together.
	maxHeader = 1 << 20
	// maxContentValue is how much of a Content- field is looked at.
	maxContentValue = 8 << 10
)

// header reads the header of the message or of a part, with the empty line after it. Each line
// must be a field or the rest of one: with the empty line missing, the server takes the body for
// more header and gives it to no one. A field that says what the part is could, given twice
// with different values, be read either way.
func (f *fitter) header(bs imap.BodyStructure, top bool) bool {
	fields := map[string][]byte{} // those of partFields
	again := map[string][]byte{}  // those given a second time
	into := fields
	key := "" // the one being read
	size := 0
	for first := true; ; first = false {
		line, ok := f.lines.next()
		size += line.size
		if !ok {
			// A message may be a header alone.
			_, multi := bs.(*imap.BodyStructureMultiPart)
			return top && !multi && len(again) == 0 && f.saysWhat(fields, bs)
		}
		if line.bareCR || size > maxHeader {
			return false
		}
		text := line.text
		switch {
		case len(text) == 0:
			for key, value := range again {
				if !bytes.Equal(value, fields[key]) || len(value) == maxContentValue {
					return false
				}
			}
			// The fields may be below an empty line, where the server takes them for text. In a
			// digest they are those of an attached message.
			text, ok := bs.(*imap.BodyStructureSinglePart)
			if !top && ok && isText(text) && len(fields) == 0 && contentField.Match(bytes.TrimLeft(f.lines.data, " \t\r\n")) {
				return false
			}
			return f.saysWhat(fields, bs)
		case text[0] == ' ' || text[0] == '\t':
			if first {
				return false
			}
		case top && first && (bytes.HasPrefix(text, []byte("From ")) || bytes.HasPrefix(text, []byte(">From "))):
			// The line mbox files put before a message.
			key = ""
		case !headerField.Match(text):
			return false
		default:
			var name []byte
			name, text, _ = bytes.Cut(text, []byte(":"))
			key = strings.ToLower(string(name))
			// With a space before the colon, some readers end the header there.
			if strings.HasPrefix(key, "content-") && strings.ContainsAny(key, " \t") {
				return false
			}
			if !slices.Contains(partFields, key) {
				key = ""
				break
			}
			into = fields
			if _, twice := fields[key]; twice {
				into = again
			}
			if _, more := into[key]; more {
				return false
			}
			into[key] = nil
		}
		if key != "" {
			into[key] = append(into[key], text[:min(len(text), maxContentValue-len(into[key]))]...)
		}
	}
}

// saysWhat reports whether the Content- fields of a header say what the server's structure does,
// so that it has read them all. It notes the name they give a file.
func (f *fitter) saysWhat(fields map[string][]byte, bs imap.BodyStructure) bool {
	value := func(name string) string { return strings.ToLower(string(bytes.TrimSpace(fields[name]))) }
	contentType := value("content-type")
	written := mediaTypeIs.FindString(contentType)
	switch p := bs.(type) {
	case *imap.BodyStructureMultiPart:
		return written == strings.ToLower(p.MediaType()) && len(contentType) < maxContentValue &&
			oneBoundary(contentType)
	case *imap.BodyStructureSinglePart:
		listed := strings.ToLower(p.MediaType())
		// The multipart at the last level the server goes down is listed as one file.
		last := strings.HasPrefix(written, "multipart/") && listed == "application/octet-stream"
		// It lists one it cannot read as empty, so it has seen the field.
		unread := listed == "/" && !strings.HasPrefix(written, "multipart/")
		if written != "" && written != listed && !last && !unread {
			return false
		}
		if value("content-disposition") != "" && (p.Extended == nil || p.Extended.Disposition == nil) {
			return false
		}
		for _, encoding := range []string{"base64", "quoted-printable"} {
			if strings.Contains(value("content-transfer-encoding"), encoding) != strings.EqualFold(p.Encoding, encoding) {
				return false
			}
		}
		f.names[p] = writtenName(fields)
		return true
	}
	return false
}

// oneBoundary reports whether a Content-Type gives one boundary, whole or in numbered sections.
// One given twice could be read either way.
func oneBoundary(contentType string) bool {
	found := boundaryIs.FindAllStringSubmatch(quotedIs.ReplaceAllString(contentType, `""`), -1)
	sections := map[string]bool{}
	for _, m := range found {
		if len(found) > 1 && m[1] == "" || sections[m[1]] {
			return false
		}
		sections[m[1]] = true
	}
	return len(found) > 0
}

// writtenName is the file name a part's header gives, or "". The server cuts one with spaces but
// no quotes at the first, and gives none for a part whose type it cannot read.
func writtenName(fields map[string][]byte) string {
	_, disposition, _ := mime.ParseMediaType(string(fields["content-disposition"]))
	_, contentType, _ := mime.ParseMediaType(string(fields["content-type"]))
	name := cmp.Or(disposition["filename"], contentType["name"])
	words := mime.WordDecoder{CharsetReader: charset.Reader}
	if decoded, err := words.DecodeHeader(name); err == nil {
		return decoded
	}
	return name
}

// line is one line without its end. A long one is given by its start, maxLine bytes.
type line struct {
	text   []byte
	size   int  // of all of it, with its end
	bareCR bool // it ends in a carriage return alone, which some readers take for a line end
}

const maxLine = 8 << 10

// is reports whether the line is s, white space after it aside.
func (l line) is(s string) bool { return !l.bareCR && string(bytes.TrimRight(l.text, " \t")) == s }

// lineReader reads lines that end in LF, CRLF or a carriage return alone.
type lineReader struct {
	data []byte // what is left
}

// next returns the next line, or false at the end.
func (l *lineReader) next() (line, bool) {
	if len(l.data) == 0 {
		return line{}, false
	}
	n := 0
	for n < len(l.data) && l.data[n] != '\n' && l.data[n] != '\r' {
		n++
	}
	ln := line{text: l.data[:min(n, maxLine)]}
	end := n
	switch rest := l.data[n:]; {
	case bytes.HasPrefix(rest, []byte("\r\n")):
		end += 2
	case len(rest) > 0:
		end++
		ln.bareCR = rest[0] == '\r'
	}
	ln.size, l.data = end, l.data[end:]
	return ln, true
}

// lineEnd reads the end of the line a body stopped in, if there is one. It reports false when
// the body stopped in the middle of a line.
func (l *lineReader) lineEnd() bool {
	for _, end := range []string{"\n", "\r\n"} {
		if rest, ok := bytes.CutPrefix(l.data, []byte(end)); ok {
			l.data = rest
			return true
		}
	}
	// Without one, the message ends here, or the body is empty, right after its header.
	return len(l.data) == 0 || bytes.HasPrefix(l.data, []byte("--"))
}
